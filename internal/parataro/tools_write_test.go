package parataro

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type writeParity struct {
	Notes     string            `json:"notes"`
	Now       float64           `json:"now"`
	Env       map[string]string `json:"env"`
	Templates map[string]string `json:"templates"`
	Setup     []struct {
		SQL  string `json:"sql"`
		Args []any  `json:"args"`
	} `json:"setup"`
	Cases []writeParityCase `json:"cases"`
}

type writeParityCase struct {
	Name    string            `json:"name"`
	Tool    string            `json:"tool"`
	Args    map[string]any    `json:"args"`
	Context *CallContext      `json:"context"`
	Stopped bool              `json:"stopped"`
	Result  map[string]any    `json:"result"`
	Slack   []writeParityStep `json:"slack"`
	DB      writeDBState      `json:"db"`
}

type writeParityStep struct {
	Kind         string         `json:"kind"`
	Method       string         `json:"method"`
	Form         bool           `json:"form"`
	Params       map[string]any `json:"params"`
	Response     map[string]any `json:"response"`
	URL          string         `json:"url"`
	ContentType  string         `json:"content_type"`
	Body         string         `json:"body"`
	ResponseBody string         `json:"response_body"`
}

type writeDBState struct {
	Canvases []map[string]any `json:"canvases"`
	Posts    []map[string]any `json:"posts"`
	Runs     []map[string]any `json:"runs"`
}

var writeFixtureNonce = regexp.MustCompile(`(doc|img)_[0-9a-f]{12}`)

func loadWriteParity(t *testing.T) writeParity {
	t.Helper()
	data, err := os.ReadFile("testdata/tools_write_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f writeParity
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

func writeFixtureNow(now float64) time.Time {
	sec := math.Floor(now)
	return time.Unix(int64(sec), int64(math.Round((now-sec)*1e9)))
}

func writeTemplatesDir(t *testing.T, templates map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range templates {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// replayWriteSlack serves the fixture's ordered Slack API, upload and download
// requests, checking every request against the Python capture.
func replayWriteSlack(t *testing.T, steps []writeParityStep) (*SlackClient, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	var mu sync.Mutex
	var origins []string
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(steps) {
			t.Errorf("unexpected Slack request #%d %s %s", i, r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		want := steps[i]
		mu.Lock()
		origin := origins[i]
		mu.Unlock()
		switch want.Kind {
		case "api":
			if r.Method != http.MethodPost || r.URL.Path != "/api/"+want.Method {
				t.Errorf("Slack request #%d = %s %s, want POST /api/%s", i, r.Method, r.URL.Path, want.Method)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			ctype := r.Header.Get("Content-Type")
			var got map[string]any
			if want.Form {
				if !strings.HasPrefix(ctype, "application/x-www-form-urlencoded") {
					t.Errorf("request #%d Content-Type = %q, want form", i, ctype)
				}
				values, err := url.ParseQuery(string(body))
				if err != nil {
					t.Errorf("request #%d form body: %v", i, err)
				}
				got = map[string]any{}
				for k, vs := range values {
					if len(vs) > 0 {
						got[k] = vs[0]
					}
				}
			} else {
				if !strings.HasPrefix(ctype, "application/json") {
					t.Errorf("request #%d Content-Type = %q, want json", i, ctype)
				}
				dec := json.NewDecoder(bytes.NewReader(body))
				dec.UseNumber()
				if err := dec.Decode(&got); err != nil {
					t.Errorf("request #%d JSON body: %v", i, err)
				}
			}
			sameJSON(t, got, want.Params)
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(want.Response); err != nil {
				t.Error(err)
			}
		case "upload":
			if r.Method != http.MethodPost || origin != want.URL {
				t.Errorf("upload request = %s %s, want POST %s", r.Method, origin, want.URL)
			}
			if auth := r.Header.Get("Authorization"); auth != "" {
				t.Errorf("upload Authorization = %q, want none", auth)
			}
			if ctype := r.Header.Get("Content-Type"); ctype != want.ContentType {
				t.Errorf("upload Content-Type = %q, want %q", ctype, want.ContentType)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if string(body) != want.Body {
				t.Errorf("upload body = %q, want %q", body, want.Body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case "download":
			if r.Method != http.MethodGet || origin != want.URL {
				t.Errorf("download request = %s %s, want GET %s", r.Method, origin, want.URL)
			}
			if auth := r.Header.Get("Authorization"); auth != "Bearer fixture-token" {
				t.Errorf("download Authorization = %q, want fixture token", auth)
			}
			if ua := r.Header.Get("User-Agent"); ua != SlackDownloadUserAgent {
				t.Errorf("download User-Agent = %q, want %q", ua, SlackDownloadUserAgent)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, want.ResponseBody)
		default:
			t.Errorf("unknown fixture request kind %q", want.Kind)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}, func(r *http.Request) {
		mu.Lock()
		origins = append(origins, r.URL.String())
		mu.Unlock()
	})
	return client, &calls
}

func snapshotWriteDB(t *testing.T, store Store) writeDBState {
	t.Helper()
	query := func(sql string) []map[string]any {
		rows, err := store.X(context.Background(), sql)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, map[string]any(row))
		}
		return out
	}
	return writeDBState{
		Canvases: query("SELECT owner, canvas_id, role, created_at FROM canvases ORDER BY owner"),
		Posts:    query("SELECT channel, ts, run_id, thread_ts, recipient, proactive, posted_at, deleted FROM posts ORDER BY channel, ts"),
		Runs:     query("SELECT id, note FROM runs ORDER BY id"),
	}
}

func writeNormalizedJSON(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func writeNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func writeJSONClose(a, b any, tol float64) bool {
	if af, ok := writeNumber(a); ok {
		bf, ok := writeNumber(b)
		return ok && math.Abs(af-bf) <= tol
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			other, ok := bv[k]
			if !ok || !writeJSONClose(v, other, tol) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !writeJSONClose(av[i], bv[i], tol) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func assertWriteDB(t *testing.T, store Store, want writeDBState) {
	t.Helper()
	got := snapshotWriteDB(t, store)
	gn, wn := writeNormalizedJSON(t, got), writeNormalizedJSON(t, want)
	if !writeJSONClose(gn, wn, 1e-6) {
		g, _ := json.Marshal(gn)
		w, _ := json.Marshal(wn)
		t.Errorf("DB state:\n got %s\nwant %s", g, w)
	}
}

func TestToolsWritePythonParity(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	f := loadWriteParity(t)
	for k, v := range f.Env {
		t.Setenv(k, v)
	}
	templatesDir := writeTemplatesDir(t, f.Templates)
	now := writeFixtureNow(f.Now)
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			store, err := storeOpen(filepath.Join(t.TempDir(), "data.db"), func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range f.Setup {
				if _, err := store.X(context.Background(), stmt.SQL, stmt.Args...); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			home := t.TempDir()
			stopPath := filepath.Join(t.TempDir(), "parataro.stopped")
			if c.Stopped {
				if err := os.WriteFile(stopPath, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			client, calls := replayWriteSlack(t, c.Slack)
			core := &Core{
				Slack: client, Store: store, Now: func() time.Time { return now },
				TemplatesDir: templatesDir, StoppedPath: stopPath,
				Files:              &Files{Home: home},
				uploadPollAttempts: 5, uploadPollInterval: time.Nanosecond,
			}
			got, err := core.CallTool(context.Background(), ToolRequest{Tool: c.Tool, Args: c.Args, Context: c.Context})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if n := int(calls.Load()); n != len(c.Slack) {
				t.Errorf("Slack calls = %d, want %d", n, len(c.Slack))
			}
			ok, _ := got["ok"].(bool)
			if c.Tool == "parataro_file_fetch" && ok {
				hostPath, _ := got["host_path"].(string)
				if hostPath == "" {
					t.Fatalf("file_fetch success has no host_path: %v", got)
				}
				var wantBody string
				for _, step := range c.Slack {
					if step.Kind == "download" {
						wantBody = step.ResponseBody
					}
				}
				if data, err := os.ReadFile(hostPath); err != nil || string(data) != wantBody {
					t.Errorf("host_path data = %q, err=%v, want %q", data, err, wantBody)
				}
				if rel, err := filepath.Rel(home, hostPath); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					t.Errorf("host_path %q is not inside Hermes home %q", hostPath, home)
				}
				gotCopy := toolClone(got)
				delete(gotCopy, "host_path")
				sandbox, _ := gotCopy["sandbox_path"].(string)
				gotCopy["sandbox_path"] = writeFixtureNonce.ReplaceAllString(sandbox, "${1}_0123456789ab")
				sameJSON(t, gotCopy, c.Result)
			} else {
				sameJSON(t, got, c.Result)
			}
			assertWriteDB(t, store, c.DB)
			if c.Tool == "parataro_file_fetch" && !ok {
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Errorf("denied file_fetch changed home: %v %v", entries, err)
				}
			}
		})
	}
}

func TestToolsWriteArgumentsRejectWrongTypes(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	cc := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		ChatID: str("C1"), ThreadTS: str("T1"), PersonalCanvasOwner: str("U1"),
		SpaceCanvasOf: str("C1"), CanPostToSpace: true,
		ReadableCanvasIDs: []string{"Fpersonal", "Fspace"}, RunID: "r1", Trigger: "message",
	}
	wrongString := []any{json.Number("1794178409.925219"), []any{"x"}, map[string]any{"x": 1}, true}
	wrongObject := []any{"x", json.Number("1"), true, []any{"x"}}
	specs := []struct {
		tool, arg, kind string
	}{
		{"parataro_canvas_create", "target", "string"},
		{"parataro_canvas_create", "markdown", "string"},
		{"parataro_canvas_create", "title", "string"},
		{"parataro_canvas_write", "target", "string"},
		{"parataro_canvas_write", "operation", "string"},
		{"parataro_canvas_write", "markdown", "string"},
		{"parataro_canvas_write", "section_heading", "string"},
		{"parataro_post", "text", "string"},
		{"parataro_post", "target", "string"},
		{"parataro_post", "thread_ts", "string"},
		{"parataro_post", "attachment", "object"},
		{"parataro_post", "attachment.filename", "nested"},
		{"parataro_post", "attachment.content", "nested"},
		{"parataro_post_edit", "channel", "string"},
		{"parataro_post_edit", "ts", "string"},
		{"parataro_post_edit", "text", "string"},
		{"parataro_post_delete", "channel", "string"},
		{"parataro_post_delete", "ts", "string"},
		{"parataro_react", "channel", "string"},
		{"parataro_react", "ts", "string"},
		{"parataro_react", "name", "string"},
		{"parataro_note", "text", "string"},
		{"parataro_file_fetch", "file_id", "string"},
	}
	for _, spec := range specs {
		values := wrongString
		if spec.kind == "object" {
			values = wrongObject
		}
		for i, value := range values {
			t.Run(spec.tool+"/"+spec.arg+"/"+strconv.Itoa(i), func(t *testing.T) {
				logPath := installFakeSQLite(t)
				home := t.TempDir()
				bogusTemplates := filepath.Join(t.TempDir(), "not-a-dir")
				if err := os.WriteFile(bogusTemplates, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				stopPath := filepath.Join(t.TempDir(), "parataro.stopped")
				if err := os.WriteFile(stopPath, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				var slackCalls atomic.Int32
				client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					slackCalls.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				}, nil)
				core := &Core{
					Slack: client, Store: store, TemplatesDir: bogusTemplates, StoppedPath: stopPath,
					Files:              &Files{Home: home},
					uploadPollAttempts: 5, uploadPollInterval: time.Nanosecond,
				}
				args := map[string]any{}
				if spec.kind == "nested" {
					args["attachment"] = map[string]any{strings.TrimPrefix(spec.arg, "attachment."): value}
				} else {
					args[spec.arg] = value
				}
				got, err := core.CallTool(context.Background(), ToolRequest{Tool: spec.tool, Args: args, Context: cc})
				if err != nil {
					t.Fatalf("CallTool returned Go error %v", err)
				}
				if got["ok"] != false {
					t.Fatalf("result = %v, want ok:false", got)
				}
				msg, _ := got["error"].(string)
				if !strings.Contains(msg, spec.arg) {
					t.Fatalf("error %q does not name argument %q", msg, spec.arg)
				}
				if n := slackCalls.Load(); n != 0 {
					t.Errorf("Slack calls = %d, want 0", n)
				}
				if log := readSQLiteLog(t, logPath); log != "" {
					t.Errorf("DB statements = %q, want none", log)
				}
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Errorf("files home modified: %v %v", entries, err)
				}
			})
		}
	}
}

func TestCanvasWriteSerializesPerCanvas(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.X(context.Background(), "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)",
		"U1", "Fpersonal", "personal", 0); err != nil {
		t.Fatal(err)
	}
	var editCount atomic.Int32
	var mu sync.Mutex
	active, maxActive := 0, 0
	firstIn := make(chan struct{})
	secondIn := make(chan struct{})
	var firstOnce, secondOnce sync.Once
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/canvases.edit" {
			t.Errorf("unexpected Slack path %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		if editCount.Add(1) == 1 {
			firstOnce.Do(func() { close(firstIn) })
			select {
			case <-secondIn:
			case <-time.After(250 * time.Millisecond):
			}
		} else {
			secondOnce.Do(func() { close(secondIn) })
		}
		mu.Lock()
		active--
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}, nil)
	core := &Core{Slack: client, Store: store}
	cc := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		ChatID: str("C1"), PersonalCanvasOwner: str("U1"), SpaceCanvasOf: str("C1"),
		CanPostToSpace: true,
	}
	args := map[string]any{"target": "personal", "operation": "insert_at_end", "markdown": "x"}
	call := func() error {
		_, err := core.CallTool(context.Background(), ToolRequest{Tool: "parataro_canvas_write", Args: args, Context: cc})
		return err
	}
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); errs <- call() }()
	<-firstIn
	wg.Add(1)
	go func() { defer wg.Done(); errs <- call() }()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
	}
	mu.Lock()
	max := maxActive
	mu.Unlock()
	if max != 1 {
		t.Fatalf("concurrent canvases.edit = %d, want 1 (per-canvas lock)", max)
	}
}

func TestCanvasWriteInvalidatesCanvasCache(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range [][3]any{{"U1", "Fpersonal", "personal"}, {"C1", "Fspace", "space"}} {
		if _, err := store.X(context.Background(), "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)",
			row[0], row[1], row[2], 0); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	contentCalls := map[string]int{}
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/files.info":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			file := r.PostForm.Get("file")
			fmt.Fprintf(w, `{"ok":true,"file":{"id":%q,"permalink":"https://slack.com/files/%s","updated":1}}`, file, file)
		case "/api/canvases.getContent":
			var params map[string]any
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			cid, _ := params["canvas_id"].(string)
			mu.Lock()
			contentCalls[cid]++
			n := contentCalls[cid]
			mu.Unlock()
			fmt.Fprintf(w, `{"ok":true,"content":"%s v%d"}`, cid, n)
		case "/api/canvases.edit":
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected Slack path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, nil)
	core := &Core{Slack: client, Store: store}
	readCC := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		PersonalCanvasOwner: str("U1"), SpaceCanvasOf: str("C1"), CanPostToSpace: true,
		ReadableCanvasIDs: []string{"Fpersonal", "Fspace"},
	}
	writeCC := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		PersonalCanvasOwner: str("U1"), SpaceCanvasOf: str("C1"), CanPostToSpace: true,
		ReadableCanvasIDs: []string{"Fpersonal", "Fspace"}, RunID: "r1", Trigger: "message",
	}
	read := func(cid string) string {
		got, err := core.CallTool(context.Background(), ToolRequest{
			Tool: "parataro_canvas_read", Args: map[string]any{"canvas_id": cid}, Context: readCC,
		})
		if err != nil {
			t.Fatal(err)
		}
		content, _ := got["content"].(string)
		return content
	}
	if got := read("Fpersonal"); got != "Fpersonal v1" {
		t.Fatalf("initial personal content = %q", got)
	}
	if got := read("Fspace"); got != "Fspace v1" {
		t.Fatalf("initial space content = %q", got)
	}
	got, err := core.CallTool(context.Background(), ToolRequest{
		Tool:    "parataro_canvas_write",
		Args:    map[string]any{"target": "personal", "operation": "insert_at_end", "markdown": "新"},
		Context: writeCC,
	})
	if err != nil || got["ok"] != true {
		t.Fatalf("canvas_write = %v, %v", got, err)
	}
	if got := read("Fpersonal"); got != "Fpersonal v2" {
		t.Fatalf("personal after write = %q, want refreshed v2", got)
	}
	if got := read("Fspace"); got != "Fspace v1" {
		t.Fatalf("unrelated space canvas = %q, want cached v1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if contentCalls["Fpersonal"] != 2 || contentCalls["Fspace"] != 1 {
		t.Fatalf("getContent calls = %v, want personal 2, space 1", contentCalls)
	}
}

func TestCanvasCreateEmptyTemplates(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	t.Setenv("HERMES_HOME", t.TempDir())
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	var markdown any
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/conversations.open":
			_, _ = io.WriteString(w, `{"ok":true,"channel":{"id":"D3"}}`)
		case "/api/canvases.create":
			var params map[string]any
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			if doc, ok := params["document_content"].(map[string]any); ok {
				markdown = doc["markdown"]
			}
			_, _ = io.WriteString(w, `{"ok":true,"canvas_id":"Fnew"}`)
		case "/api/files.info":
			_, _ = io.WriteString(w, `{"ok":true,"file":{"id":"Fnew","permalink":"https://slack.com/files/Fnew"}}`)
		default:
			t.Errorf("unexpected Slack path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, nil)
	core := &Core{Slack: client, Store: store}
	cc := &CallContext{SessionID: "s1", Kind: "dm", Requester: str("U3"), PersonalCanvasOwner: str("U3")}
	got, err := core.CallTool(context.Background(), ToolRequest{
		Tool: "parataro_canvas_create", Args: map[string]any{"target": "personal"}, Context: cc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["ok"] != true || got["created"] != true || got["canvas_id"] != "Fnew" {
		t.Fatalf("canvas_create = %v", got)
	}
	if markdown != "" {
		t.Fatalf("template fallback markdown = %#v, want empty string", markdown)
	}
}

func TestReact(t *testing.T) {
	cc := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		ChatID: str("C1"), PersonalCanvasOwner: str("U1"), SpaceCanvasOf: str("C1"),
		CanPostToSpace: true, RunID: "r1", Trigger: "message",
	}
	t.Run("success defaults channel and trims name", func(t *testing.T) {
		var calls atomic.Int32
		var gotMethod, gotPath, gotContentType string
		var gotBody []byte
		client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			gotMethod, gotPath, gotContentType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			gotBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}, nil)
		core := &Core{Slack: client}
		got, err := core.CallTool(context.Background(), ToolRequest{
			Tool: "parataro_react", Args: map[string]any{"ts": "T1", "name": ":eyes:"}, Context: cc,
		})
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got, map[string]any{"ok": true, "reacted": true, "channel": "C1", "name": "eyes"})
		if calls.Load() != 1 {
			t.Fatalf("Slack calls = %d, want 1", calls.Load())
		}
		if gotMethod != http.MethodPost || gotPath != "/api/reactions.add" || !strings.HasPrefix(gotContentType, "application/json") {
			t.Fatalf("Slack request = %s %s Content-Type %q", gotMethod, gotPath, gotContentType)
		}
		var params map[string]any
		dec := json.NewDecoder(bytes.NewReader(gotBody))
		dec.UseNumber()
		if err := dec.Decode(&params); err != nil {
			t.Fatalf("request body %q: %v", gotBody, err)
		}
		sameJSON(t, params, map[string]any{"channel": "C1", "timestamp": "T1", "name": "eyes"})
	})

	t.Run("other channel refused", func(t *testing.T) {
		var calls atomic.Int32
		client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}, nil)
		core := &Core{Slack: client}
		got, err := core.CallTool(context.Background(), ToolRequest{
			Tool: "parataro_react", Args: map[string]any{"channel": "C9", "ts": "T1", "name": "eyes"}, Context: cc,
		})
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got, map[string]any{"ok": false, "error": "今いる場の投稿にだけ付けられます"})
		if calls.Load() != 0 {
			t.Fatalf("Slack calls = %d, want 0", calls.Load())
		}
	})

	t.Run("stopped refused", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "parataro.stopped"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERMES_HOME", home)
		var calls atomic.Int32
		client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}, nil)
		core := &Core{Slack: client}
		got, err := core.CallTool(context.Background(), ToolRequest{
			Tool: "parataro_react", Args: map[string]any{"ts": "T1", "name": "eyes"}, Context: cc,
		})
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got, map[string]any{"ok": false, "error": "全体停止中のため付けません"})
		if calls.Load() != 0 {
			t.Fatalf("Slack calls = %d, want 0", calls.Load())
		}
	})

	t.Run("empty ts or name refused", func(t *testing.T) {
		for _, args := range []map[string]any{
			{"name": "eyes"},
			{"ts": "T1"},
			{"ts": "T1", "name": "::"},
		} {
			var calls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}, nil)
			core := &Core{Slack: client}
			got, err := core.CallTool(context.Background(), ToolRequest{
				Tool: "parataro_react", Args: args, Context: cc,
			})
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, map[string]any{"ok": false, "error": "ts と name が要ります"})
			if calls.Load() != 0 {
				t.Fatalf("Slack calls = %d, want 0 for args %v", calls.Load(), args)
			}
		}
	})

	t.Run("already_reacted is success", func(t *testing.T) {
		client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":false,"error":"already_reacted"}`)
		}, nil)
		core := &Core{Slack: client}
		got, err := core.CallTool(context.Background(), ToolRequest{
			Tool: "parataro_react", Args: map[string]any{"ts": "T1", "name": "eyes"}, Context: cc,
		})
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got, map[string]any{"ok": true, "reacted": true, "channel": "C1", "name": "eyes"})
	})
}

func TestPostStoppedMarkerFromHermesHome(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "parataro.stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERMES_HOME", home)
	var calls atomic.Int32
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}, nil)
	core := &Core{Slack: client}
	cc := &CallContext{
		SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
		ChatID: str("C1"), PersonalCanvasOwner: str("U1"), SpaceCanvasOf: str("C1"),
		CanPostToSpace: true, RunID: "r1", Trigger: "message",
	}
	got, err := core.CallTool(context.Background(), ToolRequest{
		Tool: "parataro_post", Args: map[string]any{"text": "x"}, Context: cc,
	})
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, got, map[string]any{"ok": false, "error": "全体停止中のため送りません"})
	if calls.Load() != 0 {
		t.Fatalf("Slack calls = %d, want 0", calls.Load())
	}
}

func TestPostAndNoteRequireRunContext(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	base := func() *CallContext {
		return &CallContext{
			SessionID: "s1", Kind: "public_channel", Requester: str("U1"), Space: str("C1"),
			ChatID: str("C1"), ThreadTS: str("T1"), PersonalCanvasOwner: str("U1"),
			SpaceCanvasOf: str("C1"), CanPostToSpace: true,
			ReadableCanvasIDs: []string{"Fpersonal", "Fspace"}, RunID: "r1", Trigger: "message",
		}
	}
	cases := []struct {
		name, tool string
		mutate     func(*CallContext)
	}{
		{"post empty run_id", "parataro_post", func(cc *CallContext) { cc.RunID = "" }},
		{"post empty trigger", "parataro_post", func(cc *CallContext) { cc.Trigger = "" }},
		{"post invalid trigger", "parataro_post", func(cc *CallContext) { cc.Trigger = "manual" }},
		{"note empty run_id", "parataro_note", func(cc *CallContext) { cc.RunID = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installFakeSQLite(t)
			var slackCalls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				slackCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}, nil)
			core := &Core{
				Slack: client, Store: store,
				StoppedPath: filepath.Join(t.TempDir(), "parataro.stopped"),
			}
			cc := base()
			tc.mutate(cc)
			got, err := core.CallTool(context.Background(), ToolRequest{
				Tool: tc.tool, Args: map[string]any{"text": "x"}, Context: cc,
			})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			sameJSON(t, got, map[string]any{"ok": false, "error": contextMissingError})
			if n := slackCalls.Load(); n != 0 {
				t.Errorf("Slack calls = %d, want 0", n)
			}
			if log := readSQLiteLog(t, logPath); log != "" {
				t.Errorf("DB statements = %q, want none", log)
			}
		})
	}
}
