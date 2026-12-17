package parataro

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type toolsParity struct {
	Notes string `json:"notes"`
	Now   float64
	Env   map[string]string
	Setup []struct {
		SQL  string
		Args []any
	}
	Cases []struct {
		Name    string
		Tool    string
		Args    map[string]any
		Context *CallContext
		Result  map[string]any
		Slack   []struct {
			Method   string
			Form     bool
			Params   map[string]any
			Response map[string]any
		}
	}
}

func loadToolsParity(t *testing.T) toolsParity {
	t.Helper()
	data, err := os.ReadFile("testdata/tools_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f toolsParity
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

// localizeExpected converts expected local-time ISO strings to this machine's
// zone, matching StoreISO, so fixtures generated in another TZ still compare.
func localizeExpected(v any, key string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = localizeExpected(val, k)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = localizeExpected(val, key)
		}
		return out
	case string:
		if key == "updated" || key == "started_at" {
			if parsed, err := time.Parse("2006-01-02T15:04:05-0700", t); err == nil {
				return parsed.Local().Format("2006-01-02T15:04:05-0700")
			}
		}
	}
	return v
}

func TestToolsPythonParity(t *testing.T) {
	f := loadToolsParity(t)
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	sec := math.Floor(f.Now)
	now := time.Unix(int64(sec), int64(math.Round((f.Now-sec)*1e9)))
	for k, v := range f.Env {
		t.Setenv(k, v)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range f.Setup {
				if _, err := store.X(context.Background(), stmt.SQL, stmt.Args...); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			var calls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(c.Slack) {
					t.Errorf("unexpected Slack request #%d %s", i, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				want := c.Slack[i]
				if r.Method != http.MethodPost || r.URL.Path != "/api/"+want.Method {
					t.Errorf("Slack request = %s %s, want POST /api/%s", r.Method, r.URL.Path, want.Method)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				ctype := r.Header.Get("Content-Type")
				if want.Form {
					if !strings.HasPrefix(ctype, "application/x-www-form-urlencoded") {
						t.Errorf("Content-Type = %q, want form", ctype)
					}
					values, err := url.ParseQuery(string(body))
					if err != nil {
						t.Errorf("form body: %v", err)
					}
					got := map[string]any{}
					for k, vs := range values {
						if len(vs) > 0 {
							got[k] = vs[0]
						}
					}
					sameJSON(t, got, want.Params)
				} else {
					if !strings.HasPrefix(ctype, "application/json") {
						t.Errorf("Content-Type = %q, want json", ctype)
					}
					var got any
					dec := json.NewDecoder(bytes.NewReader(body))
					dec.UseNumber()
					if err := dec.Decode(&got); err != nil {
						t.Errorf("json body: %v", err)
					}
					sameJSON(t, got, want.Params)
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(want.Response); err != nil {
					t.Error(err)
				}
			}, nil)
			core := &Core{Slack: client, Store: store, Now: func() time.Time { return now }}
			got, err := core.CallTool(context.Background(), ToolRequest{
				Tool: c.Tool, Args: c.Args, Context: c.Context,
			})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if n := int(calls.Load()); n != len(c.Slack) {
				t.Errorf("Slack calls = %d, want %d", n, len(c.Slack))
			}
			sameJSON(t, got, localizeExpected(c.Result, ""))
		})
	}
}

func TestOnlyReadOnlyToolsAreExposed(t *testing.T) {
	sideEffecting := []string{
		"parataro_canvas_create", "parataro_canvas_write", "parataro_post",
		"parataro_post_edit", "parataro_post_delete", "parataro_file_fetch",
		"parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel",
		"parataro_note", "", "unknown",
	}
	for _, name := range sideEffecting {
		if _, err := (&Core{}).CallTool(context.Background(), ToolRequest{Tool: name}); !errors.Is(err, ErrUnsupportedTool) {
			t.Errorf("CallTool(%q) error = %v, want ErrUnsupportedTool", name, err)
		}
	}
}

func TestCanvasCacheHonorsUpdated(t *testing.T) {
	var updated atomic.Int64
	var contentCalls atomic.Int32
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/files.info":
			_, _ = io.WriteString(w, `{"ok":true,"file":{"id":"F1","updated":`+strconv.FormatInt(updated.Load(), 10)+`}}`)
		case "/api/canvases.getContent":
			contentCalls.Add(1)
			_, _ = io.WriteString(w, `{"ok":true,"content":"version `+strconv.FormatInt(int64(contentCalls.Load()), 10)+`"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, nil)
	core := &Core{Slack: client}
	cc := &CallContext{SessionID: "s1", ReadableCanvasIDs: []string{"F1"}}
	updated.Store(1)
	first, err := core.CallTool(context.Background(), ToolRequest{Tool: "parataro_canvas_read", Args: map[string]any{"canvas_id": "F1"}, Context: cc})
	if err != nil {
		t.Fatal(err)
	}
	second, err := core.CallTool(context.Background(), ToolRequest{Tool: "parataro_canvas_read", Args: map[string]any{"canvas_id": "F1"}, Context: cc})
	if err != nil {
		t.Fatal(err)
	}
	if contentCalls.Load() != 1 || second["content"] != first["content"] {
		t.Fatalf("cache miss: calls=%d first=%v second=%v", contentCalls.Load(), first["content"], second["content"])
	}
	updated.Store(2)
	third, err := core.CallTool(context.Background(), ToolRequest{Tool: "parataro_canvas_read", Args: map[string]any{"canvas_id": "F1"}, Context: cc})
	if err != nil {
		t.Fatal(err)
	}
	if contentCalls.Load() != 2 || third["content"] != "version 2" {
		t.Fatalf("stale cache: calls=%d third=%v", contentCalls.Load(), third["content"])
	}
}

// installFakeSQLite replaces sqlite3 on PATH with a logger that returns no rows.
// Existing stores keep their path, but every statement runs this script.
func installFakeSQLite(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "statements.log")
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n{ cat; printf '\\n--END--\\n'; } >> \"$PARATARO_SQLITE_LOG\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "sqlite3"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PARATARO_SQLITE_LOG", logPath)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func readSQLiteLog(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestReadToolHonorsContextDeadline(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	dbPath := filepath.Join(t.TempDir(), "data.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// A separate sqlite3 process holds an EXCLUSIVE write transaction. WAL
	// readers block while locking_mode=EXCLUSIVE is held by that connection.
	lock := exec.Command("sqlite3", "-init", os.DevNull, "-batch", "-bail", dbPath)
	stdin, err := lock.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := lock.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	lock.Stderr = &stderr
	if err := lock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if lock.ProcessState == nil {
			_ = lock.Process.Kill()
			_ = lock.Wait()
		}
	})
	script := "PRAGMA locking_mode=EXCLUSIVE;\nBEGIN EXCLUSIVE;\nINSERT INTO kv(k,v) VALUES('lock','1');\nSELECT 'locked';\n"
	if _, err := io.WriteString(stdin, script); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	locked := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("exclusive lock process: %v: %s", err, stderr.String())
		}
		if strings.TrimSpace(line) == "locked" {
			locked = true
			break
		}
	}
	if !locked {
		t.Fatal("exclusive lock process did not report lock")
	}
	core := &Core{Store: store}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	got, err := core.CallTool(ctx, ToolRequest{Tool: "parataro_timer_list", Context: &CallContext{SessionID: "s1"}})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CallTool = %v, %v after %s; want context.DeadlineExceeded", got, err, elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("CallTool waited %s, want prompt cancellation", elapsed)
	}
}

func TestToolArgumentsRejectWrongTypes(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := installFakeSQLite(t)
	cc := &CallContext{
		SessionID: "s1", Kind: "public_channel",
		Requester: str("U1"), Space: str("C1"), ChatID: str("C1"),
		ThreadTS: str("T0"), Viewing: str("C1"),
		PersonalCanvasOwner: str("U1"), CanPostToSpace: true,
		ReadableCanvasIDs: []string{"F1"},
	}
	wrongString := []any{json.Number("1794178409.925219"), []any{"x"}, map[string]any{"x": 1}, true}
	wrongInt := []any{"abc", " 1.5 ", []any{1}, map[string]any{"x": 1}, true}
	specs := []struct {
		tool string
		args map[string]string // argument name -> kind
	}{
		{"parataro_canvas_read", map[string]string{"canvas_id": "string"}},
		{"parataro_delivery_prefs", map[string]string{"user_id": "string"}},
		{"parataro_thread_read", map[string]string{"thread_ts": "string", "days": "integer"}},
		{"parataro_timer_list", map[string]string{}},
		{"parataro_user_email", map[string]string{"user_id": "string"}},
		{"parataro_my_records", map[string]string{"limit": "integer"}},
	}
	covered := map[string]bool{}
	for _, spec := range specs {
		for arg, kind := range spec.args {
			values := wrongString
			if kind == "integer" {
				values = wrongInt
			}
			for i, value := range values {
				t.Run(spec.tool+"/"+arg+"/"+strconv.Itoa(i), func(t *testing.T) {
					var slackCalls atomic.Int32
					client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
						slackCalls.Add(1)
						w.WriteHeader(http.StatusInternalServerError)
					}, nil)
					_ = os.Remove(logPath)
					core := &Core{Slack: client, Store: store}
					got, err := core.CallTool(context.Background(), ToolRequest{
						Tool: spec.tool, Args: map[string]any{arg: value}, Context: cc,
					})
					if err != nil {
						t.Fatalf("CallTool returned Go error %v", err)
					}
					if got["ok"] != false {
						t.Fatalf("result = %v, want ok:false", got)
					}
					msg, _ := got["error"].(string)
					if !strings.Contains(msg, arg) {
						t.Fatalf("error %q does not name argument %q", msg, arg)
					}
					if n := slackCalls.Load(); n != 0 {
						t.Errorf("Slack calls = %d, want 0", n)
					}
					if log := readSQLiteLog(t, logPath); log != "" {
						t.Errorf("DB statements = %q, want none", log)
					}
				})
			}
			covered[spec.tool+"/"+arg] = true
		}
	}
	for _, spec := range specs {
		for arg := range spec.args {
			if !covered[spec.tool+"/"+arg] {
				t.Errorf("argument %s/%s was not covered", spec.tool, arg)
			}
		}
	}
}

func TestToolLimitParsing(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := installFakeSQLite(t)
	cc := &CallContext{SessionID: "s1", Requester: str("U1")}
	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{"absent default", map[string]any{}, 20},
		{"null default", map[string]any{"limit": nil}, 20},
		{"numeric string whitespace", map[string]any{"limit": " \t7\n"}, 7},
		{"1e100 clamps high", map[string]any{"limit": json.Number("1e100")}, 100},
		{"above MaxInt64 clamps high", map[string]any{"limit": json.Number("9223372036854775808")}, 100},
		{"MaxInt64 clamps high", map[string]any{"limit": json.Number("9223372036854775807")}, 100},
		{"negative clamps low", map[string]any{"limit": json.Number("-5")}, 1},
		{"zero clamps low", map[string]any{"limit": json.Number("0")}, 1},
		{"large string clamps high", map[string]any{"limit": "99999999999999999999"}, 100},
		{"negative string clamps low", map[string]any{"limit": " -3 "}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(logPath)
			core := &Core{Store: store}
			got, err := core.CallTool(context.Background(), ToolRequest{
				Tool: "parataro_my_records", Args: tc.args, Context: cc,
			})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if got["ok"] != true {
				t.Fatalf("result = %v, want ok:true", got)
			}
			log := readSQLiteLog(t, logPath)
			want := ".parameter set ?3 " + strconv.Itoa(tc.want) + "\n"
			if !strings.Contains(log, want) {
				t.Fatalf("limit SQL did not bind %d; log:\n%s", tc.want, log)
			}
		})
	}
}

func TestToolDaysParsing(t *testing.T) {
	const nowSec = 1_000_000.0
	for _, tc := range []struct {
		name    string
		args    map[string]any
		wantErr bool
		days    float64
	}{
		{"absent default", map[string]any{}, false, 1},
		{"null default", map[string]any{"days": nil}, false, 1},
		{"zero default", map[string]any{"days": json.Number("0")}, false, 1},
		{"numeric string whitespace", map[string]any{"days": " 2 "}, false, 2},
		{"negative finite", map[string]any{"days": json.Number("-1")}, false, -1},
		{"1e100 rejected", map[string]any{"days": json.Number("1e100")}, true, 0},
		{"above MaxInt64 rejected", map[string]any{"days": json.Number("9223372036854775808")}, true, 0},
		{"below MinInt64 rejected", map[string]any{"days": json.Number("-9223372036854775809")}, true, 0},
		{"large string rejected", map[string]any{"days": "99999999999999999999"}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			oldestCh := make(chan string, 8)
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				select {
				case oldestCh <- r.PostForm.Get("oldest"):
				default:
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":true,"messages":[]}`)
			}, nil)
			core := &Core{Slack: client, Now: func() time.Time { return time.Unix(int64(nowSec), 0) }}
			cc := &CallContext{SessionID: "s1", Space: str("C1")}
			got, err := core.CallTool(context.Background(), ToolRequest{
				Tool: "parataro_thread_read", Args: tc.args, Context: cc,
			})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if tc.wantErr {
				if got["ok"] != false {
					t.Fatalf("result = %v, want ok:false", got)
				}
				msg, _ := got["error"].(string)
				if !strings.Contains(msg, "days") {
					t.Fatalf("error %q does not name argument days", msg)
				}
				if n := calls.Load(); n != 0 {
					t.Errorf("Slack calls = %d, want 0", n)
				}
				return
			}
			if got["ok"] != true {
				t.Fatalf("result = %v, want ok:true", got)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("Slack calls = %d, want 1", n)
			}
			want := strconv.FormatFloat(nowSec-86400*tc.days, 'f', -1, 64)
			if oldest := <-oldestCh; oldest != want {
				t.Fatalf("oldest = %q, want %q", oldest, want)
			}
		})
	}
}
