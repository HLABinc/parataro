package parataro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func runTestCore(t *testing.T, now time.Time, handler http.HandlerFunc) (*Core, Store) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := storeOpen(filepath.Join(t.TempDir(), "data.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	var client *SlackClient
	if handler != nil {
		client = slackTestClient(t, handler, nil)
	}
	return &Core{
		Slack:        client,
		Store:        store,
		Now:          func() time.Time { return now },
		TemplatesDir: filepath.Join(t.TempDir(), "templates"),
		StoppedPath:  filepath.Join(t.TempDir(), "parataro.stopped"),
	}, store
}

func runTestJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func runTestParams(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, vs := range values {
			if len(vs) > 0 {
				out[k] = vs[0]
			}
		}
		return out
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func runTestFacts(t *testing.T, contextText string) map[string]any {
	t.Helper()
	const open = "<parataro:facts>\n"
	start := strings.Index(contextText, open)
	if start < 0 {
		t.Fatalf("facts fence missing in %q", contextText)
	}
	rest := contextText[start+len(open):]
	end := strings.Index(rest, "\n</parataro>")
	if end < 0 {
		t.Fatalf("facts fence end missing in %q", contextText)
	}
	var facts map[string]any
	if err := json.Unmarshal([]byte(rest[:end]), &facts); err != nil {
		t.Fatalf("facts JSON: %v\n%s", err, rest[:end])
	}
	return facts
}

func runTestMessageArgs(chatID, chatType, userID, threadID, text string) map[string]any {
	return map[string]any{
		"session_id":   "sess1",
		"message_text": text,
		"cron_job_id":  nil,
		"env": map[string]any{
			"platform":  "slack",
			"chat_id":   chatID,
			"chat_type": chatType,
			"actor_id":  "",
			"user_id":   userID,
			"thread_id": threadID,
		},
	}
}

func runTestResolve(t *testing.T, core *Core, args map[string]any) map[string]any {
	t.Helper()
	res, err := core.CallRPC(context.Background(), RPCRequest{Op: "resolve_run", Args: args})
	return rpcMustOK(t, res, err)
}

func TestRPCResolveRunMessageChannelIgnoresViewedChannel(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	var calls []string
	core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		params := runTestParams(t, r)
		switch r.URL.Path {
		case "/api/conversations.info":
			if params["channel"] != "C1" {
				t.Errorf("channel = %v", params["channel"])
			}
			runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
		case "/api/users.info":
			if params["user"] != "U1" {
				t.Errorf("user = %v", params["user"])
			}
			runTestJSON(w, `{"ok":true,"user":{"profile":{"email":"u1@example.org"}}}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "U1", "Fp", "personal", 1.0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "C1", "Fs", "space", 1.0); err != nil {
		t.Fatal(err)
	}
	message := "[Slack app context: user is viewing channel C9]\n\nhi"
	res := runTestResolve(t, core, runTestMessageArgs("C1", "group", "U1", "1700.1", message))
	if res["action"] != "ready" {
		t.Fatalf("action = %v", res["action"])
	}
	if got := strings.Join(calls, ","); got != "/api/conversations.info,/api/users.info" {
		t.Fatalf("Slack calls = %s", got)
	}
	state := res["state"].(map[string]any)
	wantRunID := fmt.Sprintf("sess1:%d", now.UnixMilli())
	if state["session_id"] != "sess1" || state["message_text"] != message || state["run_id"] != wantRunID ||
		state["trigger"] != "message" || state["lock_key"] != "C1:1700.1" {
		t.Fatalf("state = %v", state)
	}
	if state["started_at"] != float64(now.UnixNano())/1e9 {
		t.Fatalf("started_at = %v", state["started_at"])
	}
	ctxMap := state["context"].(map[string]any)
	if len(ctxMap) != 13 {
		t.Fatalf("context keys = %d: %v", len(ctxMap), ctxMap)
	}
	if ctxMap["kind"] != "public_channel" || ctxMap["requester"] != "U1" || ctxMap["space"] != "C1" ||
		ctxMap["chat_id"] != "C1" || ctxMap["thread_ts"] != "1700.1" || ctxMap["can_post_to_space"] != true ||
		ctxMap["run_id"] != wantRunID || ctxMap["trigger"] != "message" {
		t.Fatalf("context = %v", ctxMap)
	}
	ids, _ := ctxMap["readable_canvas_ids"].([]string)
	if len(ids) != 2 || ids[0] != "Fp" || ids[1] != "Fs" {
		t.Fatalf("readable ids = %v", ctxMap["readable_canvas_ids"])
	}
	facts := state["facts"].(map[string]any)
	if facts["now"] != now.Format("2006-01-02 15:04 (Mon) MST") || facts["trigger"] != "message" ||
		facts["first_contact"] != true || facts["requester_email"] != "u1@example.org" ||
		facts["kind"] != "public_channel" {
		t.Fatalf("facts = %v", facts)
	}
	canvases := state["canvases"].(map[string]any)
	if canvases["personal"] != "Fp" || canvases["space"] != "Fs" {
		t.Fatalf("canvases = %v", canvases)
	}

	// A second message from the same requester is no longer first contact.
	res = runTestResolve(t, core, runTestMessageArgs("C1", "group", "U1", "1700.1", "again"))
	state = res["state"].(map[string]any)
	if facts := state["facts"].(map[string]any); facts["first_contact"] != true {
		t.Fatalf("first_contact with no run rows = %v", facts["first_contact"])
	}
	if err := store.StartRun(wantRunID, "message", map[string]any{"kind": "public_channel", "space": "C1", "requester": "U1", "thread_ts": "1700.1"}, nil); err != nil {
		t.Fatal(err)
	}
	res = runTestResolve(t, core, runTestMessageArgs("C1", "group", "U1", "1700.1", "again"))
	state = res["state"].(map[string]any)
	if facts := state["facts"].(map[string]any); facts["first_contact"] != false {
		t.Fatalf("first_contact with prior run = %v", facts["first_contact"])
	}
}

func TestRPCResolveRunDMViewingMembership(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	for _, tc := range []struct {
		name, body string
		wantSpace  any
		wantErr    bool
	}{
		{"member", `{"ok":true,"members":["U1"]}`, "C9", false},
		{"channel_not_found", `{"ok":false,"error":"channel_not_found"}`, nil, false},
		{"other_error", `{"ok":false,"error":"not_in_channel"}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.URL.Path)
				params := runTestParams(t, r)
				switch r.URL.Path {
				case "/api/conversations.members":
					if params["channel"] != "C9" {
						t.Errorf("members channel = %v", params["channel"])
					}
					runTestJSON(w, tc.body)
				case "/api/users.info":
					runTestJSON(w, `{"ok":true,"user":{"profile":{}}}`)
				default:
					t.Errorf("unexpected Slack call %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			if tc.name == "member" {
				if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "C9", "F9", "space", 1.0); err != nil {
					t.Fatal(err)
				}
			}
			args := runTestMessageArgs("D1", "dm", "U1", "", "[Slack app context: user is viewing channel C9]\n\nhi")
			res, err := core.CallRPC(ctx, RPCRequest{Op: "resolve_run", Args: args})
			if tc.wantErr {
				rpcMustFail(t, res, err, "Slack: not_in_channel")
				if strings.Join(calls, ",") != "/api/conversations.members" {
					t.Fatalf("calls = %v", calls)
				}
				return
			}
			rpcMustOK(t, res, err)
			state := res["state"].(map[string]any)
			ctxMap := state["context"].(map[string]any)
			if ctxMap["kind"] != SplitView || ctxMap["viewing"] != "C9" ||
				ctxMap["space_canvas_of"] != tc.wantSpace || ctxMap["space"] != nil ||
				ctxMap["can_post_to_space"] != false {
				t.Fatalf("context = %v", ctxMap)
			}
			if strings.Join(calls, ",") != "/api/conversations.members,/api/users.info" {
				t.Fatalf("calls = %v", calls)
			}
			canvases := state["canvases"].(map[string]any)
			if tc.wantSpace != nil {
				if canvases["space"] != "F9" {
					t.Fatalf("canvases = %v", canvases)
				}
				ids := ctxMap["readable_canvas_ids"].([]string)
				if len(ids) != 1 || ids[0] != "F9" {
					t.Fatalf("ids = %v", ids)
				}
			} else if canvases["space"] != nil {
				t.Fatalf("canvases = %v", canvases)
			}
			facts := state["facts"].(map[string]any)
			if facts["requester_email"] != nil {
				t.Fatalf("facts = %v", facts)
			}
			if state["lock_key"] != "U1:-" {
				t.Fatalf("lock_key = %v", state["lock_key"])
			}
		})
	}
}

func TestRPCResolveRunPatrolAndBeginRunFacts(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	var calls []string
	core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		params := runTestParams(t, r)
		switch r.URL.Path {
		case "/api/conversations.info":
			if params["channel"] != "C1" {
				t.Errorf("channel = %v", params["channel"])
			}
			runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
		case "/api/conversations.history":
			if params["channel"] != "C1" || params["limit"] != "100" || params["oldest"] != "-603800.0" {
				t.Errorf("history params = %v", params)
			}
			runTestJSON(w, `{"ok":true,"messages":[
			 {"ts":"900.000001","user":"U3","text":"old root","latest_reply":"1003.000001"},
			 {"ts":"1001.000001","user":"UBOT","text":"bot"},
			 {"ts":"1002.000001","user":"U2","text":"hi <@U1> & <"}
			]}`)
		case "/api/auth.test":
			runTestJSON(w, `{"ok":true,"user_id":"UBOT"}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if _, err := store.X(ctx, `INSERT INTO patrols(space,job_id,every_minutes,watermark,reaction_watermark,created_by,created_at)
VALUES(?,?,?,?,?,?,?)`, "C1", "pjob", 5, "1000.000000", 500.0, "U1", 1.0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(ctx, `INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)`,
		"C1", "900.000001", "U9", "eyes", 1, 999.5); err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(ctx, `INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)`,
		"C1", "900.000002", "UBOT", "eyes", 1, 999.6); err != nil {
		t.Fatal(err)
	}

	res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "pjob"})
	if res["action"] != "ready" {
		t.Fatalf("res = %v", res)
	}
	if strings.Join(calls, ",") != "/api/conversations.info,/api/conversations.history,/api/auth.test" {
		t.Fatalf("Slack calls = %v", calls)
	}
	state := res["state"].(map[string]any)
	if state["trigger"] != "patrol" || state["lock_key"] != "C1:-" {
		t.Fatalf("state = %v", state)
	}
	ctxMap := state["context"].(map[string]any)
	if ctxMap["kind"] != Scheduled || ctxMap["requester"] != nil || ctxMap["space"] != "C1" ||
		ctxMap["space_canvas_of"] != "C1" || ctxMap["personal_canvas_owner"] != nil ||
		ctxMap["can_post_to_space"] != true {
		t.Fatalf("context = %v", ctxMap)
	}
	facts := state["facts"].(map[string]any)
	if _, ok := facts["requester_email"]; ok {
		t.Fatalf("patrol facts have requester_email: %v", facts)
	}
	if _, ok := facts["first_contact"]; ok {
		t.Fatalf("patrol facts have first_contact: %v", facts)
	}
	activity := facts["new_activity"].(map[string]any)
	wm := 1000.0
	if activity["since"] != *StoreISO(&wm) {
		t.Fatalf("since = %v, want %v", activity["since"], *StoreISO(&wm))
	}
	newMsgs := activity["new_messages"].([]map[string]any)
	if len(newMsgs) != 1 || newMsgs[0]["ts"] != "1002.000001" || newMsgs[0]["user"] != "U2" ||
		newMsgs[0]["text"] != "hi <@U1> & <" {
		t.Fatalf("new_messages = %v", newMsgs)
	}
	threads := activity["threads_with_new_replies"].([]map[string]any)
	if len(threads) != 1 || threads[0]["ts"] != "900.000001" {
		t.Fatalf("threads = %v", threads)
	}
	reactions := activity["reactions"].([]map[string]any)
	if len(reactions) != 1 {
		t.Fatalf("reactions = %v", reactions)
	}
	at := 999.5
	sameJSON(t, reactions[0], map[string]any{
		"ts": "900.000001", "user": "U9", "reaction": "eyes", "added": json.Number("1"), "at": *StoreISO(&at),
	})
	row := rpcOneRow(t, store, "SELECT watermark, reaction_watermark FROM patrols WHERE space=?", "C1")
	if row["watermark"] != "1003.000001" {
		t.Fatalf("watermark = %v", row["watermark"])
	}
	if got, err := toFloat(row["reaction_watermark"]); err != nil || got != 1794178409.125 {
		t.Fatalf("reaction_watermark = %v (%v)", row["reaction_watermark"], err)
	}

	// begin_run on the patrol state escapes HTML in the facts fence.
	bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{
		"state": state, "waited_seconds": 0, "busy": false,
	}})
	rpcMustOK(t, bres, err)
	if bres["action"] != "continue" {
		t.Fatalf("begin_run = %v", bres)
	}
	text := bres["context"].(string)
	if !strings.Contains(text, `<parataro:default CoC>`) || !strings.Contains(text, "hi <@U1> & <") ||
		strings.Contains(text, `\u003c`) {
		t.Fatalf("begin_run context = %s", text)
	}
}

func TestRPCResolveRunPatrolNoActivityKeepsWatermark(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	var calls []string
	core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/api/conversations.info":
			runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
		case "/api/conversations.history":
			params := runTestParams(t, r)
			if params["oldest"] != "-602800.0" {
				t.Errorf("oldest = %v", params["oldest"])
			}
			runTestJSON(w, `{"ok":true,"messages":[{"ts":"1999.000001","user":"U2","text":"old"}]}`)
		case "/api/auth.test":
			runTestJSON(w, `{"ok":true,"user_id":"UBOT"}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if _, err := store.X(ctx, `INSERT INTO patrols(space,job_id,every_minutes,watermark,reaction_watermark,created_by,created_at)
VALUES(?,?,?,?,?,?,?)`, "C1", "pjob", 5, "2000.000000", 1000.0, "U1", 1.0); err != nil {
		t.Fatal(err)
	}
	res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "pjob"})
	sameJSON(t, res, map[string]any{"ok": true, "action": "block", "message": "[SILENT] no new activity"})
	row := rpcOneRow(t, store, "SELECT watermark, reaction_watermark FROM patrols WHERE space=?", "C1")
	if row["watermark"] != "2000.000000" {
		t.Fatalf("watermark changed: %v", row["watermark"])
	}
	if got, err := toFloat(row["reaction_watermark"]); err != nil || got != 1000.0 {
		t.Fatalf("reaction_watermark changed: %v (%v)", row["reaction_watermark"], err)
	}
	if len(calls) != 3 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestRPCResolveRunCronStoppedCapAndTimer(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	insertTimer := func(t *testing.T, store Store, id string, space, requester, thread any) {
		t.Helper()
		if _, err := store.X(ctx, `INSERT INTO timers(job_id,space,thread_ts,requester,task,due_at,created_at)
VALUES(?,?,?,?,?,?,?)`, id, space, thread, requester, "task", 1.0, 1.0); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stopped", func(t *testing.T) {
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		})
		if err := os.WriteFile(core.StoppedPath, []byte("stop"), 0o644); err != nil {
			t.Fatal(err)
		}
		insertTimer(t, store, "t1", nil, "U1", nil)
		res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "t1"})
		sameJSON(t, res, map[string]any{"ok": true, "action": "block", "message": "[SILENT] stopped"})
	})

	t.Run("cap", func(t *testing.T) {
		month := now.Local().Format("2006-01")
		var posts atomic.Int32
		var lastChannel, lastText any
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/chat.postMessage" {
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			posts.Add(1)
			params := runTestParams(t, r)
			lastChannel, lastText = params["channel"], params["text"]
			runTestJSON(w, `{"ok":true,"ts":"1.0"}`)
		})
		core.MonthlyTokenCap = 10
		core.OpsChannel = "COPS"
		insertTimer(t, store, "t1", nil, "U1", nil)
		if _, err := store.X(ctx, `INSERT INTO usage_month(month,space,requester,tokens_in,tokens_out)
VALUES(?,?,?,?,?)`, month, "-", "-", 5, 5); err != nil {
			t.Fatal(err)
		}
		res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "t1"})
		sameJSON(t, res, map[string]any{"ok": true, "action": "block", "message": "[SILENT] monthly cap"})
		if posts.Load() != 1 || lastChannel != "COPS" {
			t.Fatalf("ops post = %d %v", posts.Load(), lastChannel)
		}
		wantText := "parataro: 今月の使用量が上限 10 tokens に達したため、見回りとタイマーによる自発的な動きを止めています。"
		if lastText != wantText {
			t.Fatalf("ops text = %v", lastText)
		}
		kv := rpcOneRow(t, store, "SELECT k, v FROM kv WHERE k=?", "notified:cap:"+month)
		if kv["k"] != "notified:cap:"+month || kv["v"] != "true" {
			t.Fatalf("kv = %v", kv)
		}
		res = runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "t1"})
		sameJSON(t, res, map[string]any{"ok": true, "action": "block", "message": "[SILENT] monthly cap"})
		if posts.Load() != 1 {
			t.Fatalf("ops post repeated: %d", posts.Load())
		}
	})

	t.Run("cap-ops-post-error-still-blocks", func(t *testing.T) {
		month := now.Local().Format("2006-01")
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			runTestJSON(w, `{"ok":false,"error":"channel_not_found"}`)
		})
		core.MonthlyTokenCap = 10
		core.OpsChannel = "COPS"
		insertTimer(t, store, "t1", nil, "U1", nil)
		if _, err := store.X(ctx, `INSERT INTO usage_month(month,space,requester,tokens_in,tokens_out)
VALUES(?,?,?,?,?)`, month, "-", "-", 10, 0); err != nil {
			t.Fatal(err)
		}
		res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "t1"})
		sameJSON(t, res, map[string]any{"ok": true, "action": "block", "message": "[SILENT] monthly cap"})
		rpcOneRow(t, store, "SELECT k FROM kv WHERE k=?", "notified:cap:"+month)
	})

	t.Run("space-timer", func(t *testing.T) {
		var calls []string
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			switch r.URL.Path {
			case "/api/conversations.info":
				runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
			case "/api/users.info":
				runTestJSON(w, `{"ok":true,"user":{"profile":{"email":"u1@example.org"}}}`)
			default:
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		insertTimer(t, store, "ts1", "C1", "U1", "1700.1")
		res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "ts1"})
		if res["action"] != "ready" {
			t.Fatalf("res = %v", res)
		}
		if strings.Join(calls, ",") != "/api/conversations.info,/api/users.info" {
			t.Fatalf("calls = %v", calls)
		}
		state := res["state"].(map[string]any)
		if state["trigger"] != "timer" || state["lock_key"] != "C1:1700.1" {
			t.Fatalf("state = %v", state)
		}
		ctxMap := state["context"].(map[string]any)
		if ctxMap["kind"] != PublicChannel || ctxMap["requester"] != "U1" || ctxMap["space"] != "C1" ||
			ctxMap["chat_id"] != "C1" || ctxMap["thread_ts"] != "1700.1" || ctxMap["can_post_to_space"] != true {
			t.Fatalf("context = %v", ctxMap)
		}
		facts := state["facts"].(map[string]any)
		if facts["requester_email"] != "u1@example.org" || facts["trigger"] != "timer" {
			t.Fatalf("facts = %v", facts)
		}
		if _, ok := facts["new_activity"]; ok {
			t.Fatalf("timer facts have new_activity: %v", facts)
		}
	})

	t.Run("dm-timer", func(t *testing.T) {
		var calls []string
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			if r.URL.Path != "/api/users.info" {
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			runTestJSON(w, `{"ok":true,"user":{"profile":{}}}`)
		})
		insertTimer(t, store, "td1", nil, "U1", nil)
		res := runTestResolve(t, core, map[string]any{"session_id": "s1", "cron_job_id": "td1"})
		if res["action"] != "ready" {
			t.Fatalf("res = %v", res)
		}
		if strings.Join(calls, ",") != "/api/users.info" {
			t.Fatalf("calls = %v", calls)
		}
		state := res["state"].(map[string]any)
		if state["trigger"] != "timer" || state["lock_key"] != "U1:-" {
			t.Fatalf("state = %v", state)
		}
		ctxMap := state["context"].(map[string]any)
		if ctxMap["kind"] != DM || ctxMap["requester"] != "U1" || ctxMap["space"] != nil ||
			ctxMap["chat_id"] != nil || ctxMap["thread_ts"] != nil ||
			ctxMap["personal_canvas_owner"] != "U1" || ctxMap["can_post_to_space"] != false {
			t.Fatalf("context = %v", ctxMap)
		}
		facts := state["facts"].(map[string]any)
		if facts["requester_email"] != nil {
			t.Fatalf("facts = %v", facts)
		}
	})

	t.Run("unregistered", func(t *testing.T) {
		core, _ := runTestCore(t, now, nil)
		res, err := core.CallRPC(ctx, RPCRequest{Op: "resolve_run", Args: map[string]any{"session_id": "s1", "cron_job_id": "nope"}})
		rpcMustFail(t, res, err, "未登録の定期実行 nope")
	})
}

func TestRPCResolveRunValidation(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	spy := &rpcSpyStore{}
	core := &Core{Store: spy, Now: func() time.Time { return now }}
	for name, args := range map[string]map[string]any{
		"missing-session":   {"env": map[string]any{"platform": "slack", "chat_id": "C1"}},
		"empty-session":     {"session_id": "", "env": map[string]any{"platform": "slack", "chat_id": "C1"}},
		"nonstring-session": {"session_id": 1},
		"bad-message":       {"session_id": "s1", "message_text": 1},
		"bad-cron":          {"session_id": "s1", "cron_job_id": 1},
		"bad-env":           {"session_id": "s1", "env": "x"},
		"bad-env-field":     {"session_id": "s1", "env": map[string]any{"platform": 1}},
		"non-slack":         {"session_id": "s1", "env": map[string]any{"platform": "discord", "chat_id": "C1"}},
		"empty-chat":        {"session_id": "s1", "env": map[string]any{"platform": "slack", "chat_id": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := core.CallRPC(ctx, RPCRequest{Op: "resolve_run", Args: args})
			// non-slack / empty-chat are domain denials, not invalid args.
			if name == "non-slack" || name == "empty-chat" {
				rpcMustFail(t, res, err, "Slack 以外からの実行")
				return
			}
			rpcMustFail(t, res, err, "invalid ")
		})
	}
	if spy.calls != 0 {
		t.Fatalf("invalid args touched Store %d times", spy.calls)
	}
}

func seedRunForReply(t *testing.T, store Store, id, space, requester, thread any, started float64) {
	t.Helper()
	if _, err := store.X(context.Background(), `INSERT INTO runs(id,started_at,trigger,kind,space,requester,thread_ts,canvases)
VALUES(?,?,?,?,?,?,?,?)`, id, started, "message", "public_channel", space, requester, thread, "[]"); err != nil {
		t.Fatal(err)
	}
}

func TestRPCBeginRunMessageCanvasesAndBusy(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	personalContent := "personal body\n## parataro の設定\n- シェル: 使わない\n"
	spaceContent := "space body\n## parataro の設定\n- 組織外への共有: 禁止\n"
	var contentCalls atomic.Int32
	var repliesCalls atomic.Int32
	var replyParams map[string]any
	core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
		params := runTestParams(t, r)
		switch r.URL.Path {
		case "/api/conversations.info":
			runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
		case "/api/users.info":
			runTestJSON(w, `{"ok":true,"user":{"profile":{"email":"u1@example.org"}}}`)
		case "/api/files.info":
			file, _ := params["file"].(string)
			runTestJSON(w, `{"ok":true,"file":{"id":"`+file+`","updated":1000,"permalink":"https://x/`+file+`"}}`)
		case "/api/canvases.getContent":
			contentCalls.Add(1)
			cid, _ := params["canvas_id"].(string)
			content := personalContent
			if cid == "Fs" {
				content = spaceContent
			}
			data, _ := json.Marshal(map[string]any{"ok": true, "content": content})
			runTestJSON(w, string(data))
		case "/api/conversations.replies":
			repliesCalls.Add(1)
			replyParams = params
			runTestJSON(w, `{"ok":true,"messages":[
			 {"ts":"1794178405.100000","user":"U2","text":"while waiting"},
			 {"ts":"1794178390.0","user":"U3","text":"too old"}
			]}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "U1", "Fp", "personal", 1.0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "C1", "Fs", "space", 1.0); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPost("C1", str("1500.0"), nil, nil, str("U1"), true); err != nil {
		t.Fatal(err)
	}
	month := now.Local().Format("2006-01")
	if _, err := store.X(ctx, `INSERT INTO usage_month(month,space,requester,tokens_in,tokens_out)
VALUES(?,?,?,?,?)`, month, "C1", "U1", 5, 7); err != nil {
		t.Fatal(err)
	}

	resolveRes := runTestResolve(t, core, runTestMessageArgs("C1", "group", "U1", "1700.1", "hello"))
	state := resolveRes["state"].(map[string]any)
	runID := state["run_id"].(string)
	bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{
		"state": state, "waited_seconds": 0, "busy": false,
	}})
	rpcMustOK(t, bres, err)
	if bres["action"] != "continue" {
		t.Fatalf("begin_run = %v", bres)
	}
	settings := bres["settings"].(map[string]string)
	wantSettings := map[string]string{
		ExternalShare: "禁止", ShareWithoutApproval: "", FullDelete: "承認", Shell: "使わない", WorkFolder: "",
	}
	sameJSON(t, settings, wantSettings)

	contextText := bres["context"].(string)
	facts := runTestFacts(t, contextText)
	if facts["trigger"] != "message" || facts["kind"] != "public_channel" ||
		facts["requester"] != "U1" || facts["space"] != "C1" ||
		facts["requester_email"] != "u1@example.org" || facts["first_contact"] != true {
		t.Fatalf("facts = %v", facts)
	}
	if _, ok := facts["another_run_in_progress_on_this_thread"]; ok {
		t.Fatalf("busy fact set without busy: %v", facts)
	}
	if facts["space_tokens_this_month"] != float64(12) {
		t.Fatalf("space_tokens_this_month = %v", facts["space_tokens_this_month"])
	}
	proactive := facts["proactive_posts"].(map[string]any)["space"].(map[string]any)
	if proactive["last_24h"] != float64(1) || proactive["last_7d"] != float64(1) || proactive["latest"] == nil {
		t.Fatalf("proactive_posts = %v", proactive)
	}
	sameJSON(t, facts["settings"], wantSettings)
	if !strings.Contains(contextText, "\n  \"trigger\": \"message\"") {
		t.Fatalf("facts JSON not 2-space indented: %s", contextText)
	}

	updated := 1000.0
	updatedISO := *StoreISO(&updated)
	personalTitle := fmt.Sprintf("personal canvas of <@U1> {\"id\": \"Fp\", \"updated\": %q, \"chars\": %d, \"permalink\": \"https://x/Fp\"}",
		updatedISO, len([]rune(personalContent)))
	personalBlock := "<parataro:" + personalTitle + ">\n" + personalContent + "\n</parataro>"
	spaceTitle := fmt.Sprintf("space canvas (CoC) of <#C1> {\"id\": \"Fs\", \"updated\": %q, \"chars\": %d, \"permalink\": \"https://x/Fs\"}",
		updatedISO, len([]rune(spaceContent)))
	spaceBlock := "<parataro:" + spaceTitle + ">\n" + spaceContent + "\n</parataro>"
	personalAt := strings.Index(contextText, personalBlock)
	spaceAt := strings.Index(contextText, spaceBlock)
	if personalAt < 0 || spaceAt < 0 || !(strings.Index(contextText, "<parataro:facts>") < personalAt && personalAt < spaceAt) {
		t.Fatalf("blocks order/content wrong: %s", contextText)
	}
	if contentCalls.Load() != 2 {
		t.Fatalf("canvas content calls = %d", contentCalls.Load())
	}
	wantCanvases := fmt.Sprintf(`[{"id":"Fp","role":"personal","updated":%q},{"id":"Fs","role":"space","updated":%q}]`, updatedISO, updatedISO)
	row := rpcOneRow(t, store, `SELECT trigger, kind, space, requester, thread_ts, canvases FROM runs WHERE id=?`, runID)
	sameJSON(t, row, map[string]any{
		"trigger": "message", "kind": "public_channel", "space": "C1", "requester": "U1",
		"thread_ts": "1700.1", "canvases": wantCanvases,
	})

	// Busy and waited: posted_while_waiting is added and the canvas content cache is reused.
	bres, err = core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{
		"state": state, "waited_seconds": 10, "busy": true,
	}})
	rpcMustOK(t, bres, err)
	facts = runTestFacts(t, bres["context"].(string))
	if facts["another_run_in_progress_on_this_thread"] != true {
		t.Fatalf("busy fact missing: %v", facts)
	}
	waiting, _ := facts["posted_while_waiting"].([]any)
	if len(waiting) != 1 {
		t.Fatalf("posted_while_waiting = %v", facts["posted_while_waiting"])
	}
	first := waiting[0].(map[string]any)
	if first["ts"] != "1794178405.100000" || first["user"] != "U2" || first["text"] != "while waiting" {
		t.Fatalf("posted_while_waiting[0] = %v", first)
	}
	if repliesCalls.Load() != 1 || replyParams["channel"] != "C1" || replyParams["ts"] != "1700.1" || replyParams["limit"] != "100" {
		t.Fatalf("replies params = %v", replyParams)
	}
	if contentCalls.Load() != 2 {
		t.Fatalf("canvas content re-fetched: calls = %d", contentCalls.Load())
	}
}

func TestRPCBeginRunDefaultCoCAndEarlierRequests(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	defaultCoC := "既定の文書\n## parataro の設定\n- シェル: 使わない\n"
	personalContent := "personal only\n"
	core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/conversations.info":
			runTestJSON(w, `{"ok":true,"channel":{"is_channel":true,"is_private":false}}`)
		case "/api/users.info":
			runTestJSON(w, `{"ok":true,"user":{"profile":{}}}`)
		case "/api/files.info":
			runTestJSON(w, `{"ok":true,"file":{"id":"Fp","updated":2000,"permalink":"https://x/Fp"}}`)
		case "/api/canvases.getContent":
			runTestJSON(w, `{"ok":true,"content":"`+strings.ReplaceAll(personalContent, "\n", `\n`)+`"}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if err := os.MkdirAll(core.TemplatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.TemplatesDir, "default-coc.md"), []byte(defaultCoC), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)", "U1", "Fp", "personal", 1.0); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"prev1", "prev2"} {
		if _, err := store.X(ctx, `INSERT INTO runs(id,started_at,trigger,kind,space,requester,thread_ts,canvases)
VALUES(?,?,?,?,?,?,?,?)`, id, 1.0, "message", "public_channel", "C1", "U9", nil, "[]"); err != nil {
			t.Fatal(err)
		}
	}
	resolveRes := runTestResolve(t, core, runTestMessageArgs("C1", "group", "U1", "", "hi"))
	state := resolveRes["state"].(map[string]any)
	if state["lock_key"] != "C1:-" {
		t.Fatalf("lock_key = %v", state["lock_key"])
	}
	runID := state["run_id"].(string)
	bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{"state": state}})
	rpcMustOK(t, bres, err)
	if bres["action"] != "continue" {
		t.Fatalf("begin_run = %v", bres)
	}
	settings := bres["settings"].(map[string]string)
	if settings[Shell] != "使わない" {
		t.Fatalf("settings = %v", settings)
	}
	facts := runTestFacts(t, bres["context"].(string))
	if facts["earlier_requests_here_without_coc"] != float64(2) {
		t.Fatalf("earlier_requests_here_without_coc = %v", facts["earlier_requests_here_without_coc"])
	}
	contextText := bres["context"].(string)
	for _, want := range []string{
		"<parataro:space canvas (CoC)>\n(まだない。下の既定 CoC で動く)\n</parataro>",
		"<parataro:default CoC>\n" + defaultCoC + "\n</parataro>",
	} {
		if !strings.Contains(contextText, want) {
			t.Fatalf("context missing %q: %s", want, contextText)
		}
	}
	updated := 2000.0
	wantCanvases := fmt.Sprintf(`[{"id":"Fp","role":"personal","updated":%q}]`, *StoreISO(&updated))
	row := rpcOneRow(t, store, "SELECT canvases FROM runs WHERE id=?", runID)
	if row["canvases"] != wantCanvases {
		t.Fatalf("canvases = %v, want %v", row["canvases"], wantCanvases)
	}
}

func TestRPCBeginRunLakeLinkedContext(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	link := "https://example.slack.com/archives/C0ABC/p1700000000000100"
	text := "see " + link + " please"
	newCore := func(t *testing.T, handler http.HandlerFunc) (*Core, Store) {
		core, store := runTestCore(t, now, handler)
		core.Lake = &LakeResolver{Slack: func(_ context.Context, method string, params map[string]string) (map[string]any, error) {
			switch method {
			case "conversations.members":
				return map[string]any{"members": []any{"U1"}}, nil
			case "conversations.replies":
				return map[string]any{"messages": []any{
					map[string]any{"ts": "1700000000.000100", "user": "U1", "text": "linked body"},
				}}, nil
			default:
				return nil, errors.New("unexpected Lake Slack call")
			}
		}}
		return core, store
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/users.info":
			runTestJSON(w, `{"ok":true,"user":{"profile":{}}}`)
		default:
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}

	t.Run("slack-body", func(t *testing.T) {
		core, store := newCore(t, handler)
		resolveRes := runTestResolve(t, core, runTestMessageArgs("D1", "dm", "U1", "", text))
		state := resolveRes["state"].(map[string]any)
		if state["canvases"].(map[string]any)["personal"] != nil {
			t.Fatalf("canvases = %v", state["canvases"])
		}
		bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{"state": state}})
		rpcMustOK(t, bres, err)
		if bres["action"] != "continue" {
			t.Fatalf("begin_run = %v", bres)
		}
		contextText := bres["context"].(string)
		wantBlock := "<parataro:linked Slack thread C0ABC 1700000000.000100>\n取得元: Slack\n[リンク先] 1700000000.000100 U1: linked body\n</parataro>"
		if !strings.Contains(contextText, wantBlock) {
			t.Fatalf("context missing lake block: %s", contextText)
		}
		if !strings.Contains(contextText, "<parataro:personal canvas>\n(まだない)\n</parataro>") {
			t.Fatalf("context missing empty personal canvas block: %s", contextText)
		}
		row := rpcOneRow(t, store, "SELECT canvases FROM runs WHERE id=?", state["run_id"])
		if row["canvases"] != "[]" {
			t.Fatalf("canvases = %v", row["canvases"])
		}
	})

	t.Run("fallback-unread", func(t *testing.T) {
		core, _ := runTestCore(t, now, handler)
		core.Lake = &LakeResolver{Slack: func(context.Context, string, map[string]string) (map[string]any, error) {
			return nil, errors.New("slack down")
		}}
		resolveRes := runTestResolve(t, core, runTestMessageArgs("D1", "dm", "U1", "", text))
		state := resolveRes["state"].(map[string]any)
		bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{"state": state}})
		rpcMustOK(t, bres, err)
		contextText := bres["context"].(string)
		wantBlock := "<parataro:linked Slack thread C0ABC 1700000000.000100>\n" + LakeUnread + "\n</parataro>"
		if !strings.Contains(contextText, wantBlock) {
			t.Fatalf("context missing unread fallback: %s", contextText)
		}
	})

	t.Run("nil-lake-adds-nothing", func(t *testing.T) {
		core, _ := runTestCore(t, now, handler)
		resolveRes := runTestResolve(t, core, runTestMessageArgs("D1", "dm", "U1", "", text))
		state := resolveRes["state"].(map[string]any)
		bres, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{"state": state}})
		rpcMustOK(t, bres, err)
		if strings.Contains(bres["context"].(string), "linked Slack thread") {
			t.Fatalf("nil Lake added linked context: %s", bres["context"])
		}
	})
}

func TestRPCBeginRunValidation(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow
	validState := func() map[string]any {
		return map[string]any{
			"run_id":       "r1",
			"trigger":      "message",
			"started_at":   1000.0,
			"message_text": "",
			"context": map[string]any{
				"session_id": "s1", "kind": "dm", "requester": "U1",
				"space": nil, "chat_id": "D1", "thread_ts": nil, "viewing": nil,
				"personal_canvas_owner": "U1", "space_canvas_of": nil,
				"can_post_to_space": false, "readable_canvas_ids": []string{},
				"run_id": "r1", "trigger": "message",
			},
			"facts":    map[string]any{},
			"canvases": map[string]any{"personal": nil, "space": nil},
		}
	}
	cases := map[string]map[string]any{
		"missing-state":   {},
		"null-state":      {"state": nil},
		"string-state":    {"state": "x"},
		"missing-run-id":  {"state": func() map[string]any { s := validState(); delete(s, "run_id"); return s }()},
		"empty-run-id":    {"state": func() map[string]any { s := validState(); s["run_id"] = ""; return s }()},
		"bad-trigger":     {"state": func() map[string]any { s := validState(); s["trigger"] = "other"; return s }()},
		"string-started":  {"state": func() map[string]any { s := validState(); s["started_at"] = "1000"; return s }()},
		"missing-started": {"state": func() map[string]any { s := validState(); delete(s, "started_at"); return s }()},
		"missing-context": {"state": func() map[string]any { s := validState(); delete(s, "context"); return s }()},
		"string-context":  {"state": func() map[string]any { s := validState(); s["context"] = "x"; return s }()},
		"bad-facts":       {"state": func() map[string]any { s := validState(); s["facts"] = "x"; return s }()},
		"bad-canvases":    {"state": func() map[string]any { s := validState(); s["canvases"] = []any{}; return s }()},
		"bad-waited":      {"state": validState(), "waited_seconds": "5"},
		"bad-busy":        {"state": validState(), "busy": json.Number("1")},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			core := &Core{Store: spy, Now: func() time.Time { return now }}
			res, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: args})
			rpcMustFail(t, res, err, "invalid ")
			if spy.calls != 0 {
				t.Fatalf("invalid state touched Store %d times", spy.calls)
			}
		})
	}
	t.Run("empty-session-context", func(t *testing.T) {
		spy := &rpcSpyStore{}
		core := &Core{Store: spy, Now: func() time.Time { return now }}
		s := validState()
		s["context"].(map[string]any)["session_id"] = ""
		res, err := core.CallRPC(ctx, RPCRequest{Op: "begin_run", Args: map[string]any{"state": s}})
		rpcMustFail(t, res, err, contextMissingError)
		if spy.calls != 0 {
			t.Fatalf("empty context touched Store %d times", spy.calls)
		}
	})
}

func TestRPCRecordReplies(t *testing.T) {
	ctx := context.Background()
	now := rpcTestNow

	t.Run("missing-run", func(t *testing.T) {
		core, _ := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		})
		res, err := core.CallRPC(ctx, RPCRequest{Op: "record_replies", Args: map[string]any{"run_id": "missing"}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "recorded": 0})
	})

	t.Run("channel-thread", func(t *testing.T) {
		var calls []string
		var params map[string]any
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			switch r.URL.Path {
			case "/api/conversations.replies":
				params = runTestParams(t, r)
				runTestJSON(w, `{"ok":true,"messages":[
				 {"ts":"1000.0","user":"UBOT","text":"boundary"},
				 {"ts":"1001.000001","user":"UBOT","text":"later"},
				 {"ts":"999.999999","user":"UBOT","text":"early"},
				 {"ts":"1002.0","user":"U2","text":"human"}
				]}`)
			case "/api/auth.test":
				runTestJSON(w, `{"ok":true,"user_id":"UBOT"}`)
			default:
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		seedRunForReply(t, store, "r1", "C1", "U1", "1700.1", 1000.0)
		res, err := core.CallRPC(ctx, RPCRequest{Op: "record_replies", Args: map[string]any{"run_id": "r1"}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "recorded": 2})
		if strings.Join(calls, ",") != "/api/conversations.replies,/api/auth.test" {
			t.Fatalf("calls = %v", calls)
		}
		if params["channel"] != "C1" || params["ts"] != "1700.1" || params["limit"] != "100" {
			t.Fatalf("replies params = %v", params)
		}
		rows, err := store.X(ctx, `SELECT channel, ts, run_id, thread_ts, recipient, proactive FROM posts ORDER BY ts`)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("posts = %v", rows)
		}
		sameJSON(t, rows[0], map[string]any{
			"channel": "C1", "ts": "1000.0", "run_id": "r1", "thread_ts": "1700.1",
			"recipient": "U1", "proactive": json.Number("0"),
		})
		sameJSON(t, rows[1], map[string]any{
			"channel": "C1", "ts": "1001.000001", "run_id": "r1", "thread_ts": "1700.1",
			"recipient": "U1", "proactive": json.Number("0"),
		})
	})

	t.Run("dm-history", func(t *testing.T) {
		var calls []string
		var historyParams, openParams map[string]any
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			switch r.URL.Path {
			case "/api/conversations.open":
				openParams = runTestParams(t, r)
				runTestJSON(w, `{"ok":true,"channel":{"id":"D1"}}`)
			case "/api/conversations.history":
				historyParams = runTestParams(t, r)
				runTestJSON(w, `{"ok":true,"messages":[
				 {"ts":"1002.0","user":"UBOT","text":"reply"},
				 {"ts":"999.0","user":"UBOT","text":"before"}
				]}`)
			case "/api/auth.test":
				runTestJSON(w, `{"ok":true,"user_id":"UBOT"}`)
			default:
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		seedRunForReply(t, store, "r2", nil, "U1", nil, 1000.0)
		res, err := core.CallRPC(ctx, RPCRequest{Op: "record_replies", Args: map[string]any{"run_id": "r2"}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "recorded": 1})
		if strings.Join(calls, ",") != "/api/conversations.open,/api/conversations.history,/api/auth.test" {
			t.Fatalf("calls = %v", calls)
		}
		if openParams["users"] != "U1" {
			t.Fatalf("open params = %v", openParams)
		}
		if historyParams["channel"] != "D1" || historyParams["oldest"] != "1000.0" || historyParams["limit"] != "100" {
			t.Fatalf("history params = %v", historyParams)
		}
		row := rpcOneRow(t, store, "SELECT channel, ts, run_id, thread_ts, recipient, proactive FROM posts")
		sameJSON(t, row, map[string]any{
			"channel": "D1", "ts": "1002.0", "run_id": "r2", "thread_ts": nil,
			"recipient": "U1", "proactive": json.Number("0"),
		})
	})

	t.Run("no-messages-skips-auth-test", func(t *testing.T) {
		var calls []string
		core, store := runTestCore(t, now, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			if r.URL.Path != "/api/conversations.history" {
				t.Errorf("unexpected Slack call %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			runTestJSON(w, `{"ok":true,"messages":[]}`)
		})
		seedRunForReply(t, store, "r3", "C1", "U1", nil, 1000.0)
		res, err := core.CallRPC(ctx, RPCRequest{Op: "record_replies", Args: map[string]any{"run_id": "r3"}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "recorded": 0})
		if strings.Join(calls, ",") != "/api/conversations.history" {
			t.Fatalf("calls = %v", calls)
		}
		if !rpcNoRow(t, store, "SELECT 1 FROM posts") {
			t.Fatal("posts recorded for empty history")
		}
	})

	t.Run("validation", func(t *testing.T) {
		spy := &rpcSpyStore{}
		core := &Core{Store: spy}
		for _, args := range []map[string]any{{}, {"run_id": ""}, {"run_id": 1}, {"run_id": nil}} {
			res, err := core.CallRPC(ctx, RPCRequest{Op: "record_replies", Args: args})
			rpcMustFail(t, res, err, "invalid run_id")
		}
		if spy.calls != 0 {
			t.Fatalf("invalid run_id touched Store %d times", spy.calls)
		}
	})
}
