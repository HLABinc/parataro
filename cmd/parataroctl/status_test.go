package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func envText(values map[string]string) string {
	var b strings.Builder
	for _, k := range []string{"PARATARO_JEV_API_KEY", "PARATARO_MODEL_API_KEY", "PARATARO_MODEL_BASE_URL",
		"PARATARO_OPS_CHANNEL", "SLACK_ALLOWED_USERS", "SLACK_BOT_TOKEN"} {
		if v, ok := values[k]; ok {
			b.WriteString(k + "=" + v + "\n")
		}
	}
	return b.String()
}

// fakeSlack stands in for both Slack and the model proxy.
type fakeSlack struct {
	mu        sync.Mutex
	authCode  int
	authBody  string
	modelCode int
	posts     []map[string]string
}

func (f *fakeSlack) setAuth(code int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCode, f.authBody = code, body
}

func (f *fakeSlack) setModel(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelCode = code
}

func (f *fakeSlack) addPost(body map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, body)
}

func (f *fakeSlack) takePosts() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	posts := f.posts
	f.posts = nil
	return posts
}

func (f *fakeSlack) server(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		authCode, authBody, modelCode := f.authCode, f.authBody, f.modelCode
		f.mu.Unlock()
		if authCode == 0 {
			authCode = http.StatusOK
		}
		if modelCode == 0 {
			modelCode = http.StatusOK
		}
		switch r.URL.Path {
		case "/auth.test":
			w.WriteHeader(authCode)
			fmt.Fprint(w, authBody)
		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer model-key" {
				t.Errorf("model auth header = %q", r.Header.Get("Authorization"))
			}
			w.WriteHeader(modelCode)
			fmt.Fprint(w, `{"data":[]}`)
		case "/chat.postMessage":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
				t.Errorf("unexpected alert request: %s %s", r.Method, r.Header.Get("Content-Type"))
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("alert body: %s", err)
			}
			f.addPost(body)
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	old := slackAPI
	slackAPI = server.URL
	t.Cleanup(func() {
		slackAPI = old
		server.Close()
	})
	return server
}

func TestStatus(t *testing.T) {
	api := &fakeSlack{authCode: 200, authBody: `{"ok":true}`, modelCode: 200}
	server := api.server(t)
	for _, tc := range []struct {
		name        string
		env         map[string]string
		drop        []string
		authCode    int
		authBody    string
		modelCode   int
		pid         string
		stopped     bool
		ops         string
		wantExit    int
		wantSlack   string
		wantModel   string
		wantGateway string
		wantJev     string
		wantPosts   int
	}{{
		name: "healthy", authCode: 200, authBody: `{"ok":true}`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantSlack: "ok", wantModel: "ok", wantGateway: "ok",
		wantJev: "configured (reachability not checked)",
	}, {
		name: "stopped marker does not fail status", authBody: `{"ok":true}`, stopped: true,
		pid: fmt.Sprint(os.Getpid()), wantSlack: "ok", wantModel: "ok", wantGateway: "ok",
		wantJev: "configured (reachability not checked)",
	}, {
		name: "slack app error", authBody: `{"ok":false,"error":"invalid_auth"}`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), ops: "COPS", wantExit: 1, wantSlack: "invalid_auth", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)", wantPosts: 1,
	}, {
		name: "slack down", authCode: 500, authBody: `{}`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "error: HTTPError", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "slack bad json", authBody: `not json`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "error: JSONDecodeError", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "slack not an object", authBody: `[]`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "error: AttributeError", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "no slack token", drop: []string{"SLACK_BOT_TOKEN"}, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "error: KeyError", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "model down", authBody: `{"ok":true}`, modelCode: 503,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "ok", wantModel: "error: HTTPError",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "no model url", drop: []string{"PARATARO_MODEL_BASE_URL"}, authBody: `{"ok":true}`,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "ok", wantModel: "error: KeyError",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "gateway not running", authBody: `{"ok":true}`, modelCode: 200, pid: "not-a-pid",
		wantExit: 1, wantSlack: "ok", wantModel: "ok", wantGateway: "not running",
		wantJev: "configured (reachability not checked)",
	}, {
		name: "no gateway pid", authBody: `{"ok":true}`, modelCode: 200,
		wantExit: 1, wantSlack: "ok", wantModel: "ok", wantGateway: "not running",
		wantJev: "configured (reachability not checked)",
	}, {
		name: "gateway json pid", authBody: `{"ok":true}`, modelCode: 200,
		pid: fmt.Sprintf(`{"pid":%d,"start_time":1}`, os.Getpid()), wantSlack: "ok", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}, {
		name: "no jev key", drop: []string{"PARATARO_JEV_API_KEY"}, authBody: `{"ok":true}`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantSlack: "ok", wantModel: "ok", wantGateway: "ok",
		wantJev: "missing (approval required)",
	}, {
		name: "bad without ops channel", authBody: `{"ok":false,"error":"not_authed"}`, modelCode: 200,
		pid: fmt.Sprint(os.Getpid()), wantExit: 1, wantSlack: "not_authed", wantModel: "ok",
		wantGateway: "ok", wantJev: "configured (reachability not checked)",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			api.setAuth(tc.authCode, tc.authBody)
			api.setModel(tc.modelCode)
			api.takePosts()
			home := t.TempDir()
			values := map[string]string{
				"SLACK_BOT_TOKEN":            "fake-token",
				"PARATARO_JEV_API_KEY":       "jev-key",
				"PARATARO_MODEL_API_KEY":     "model-key",
				"PARATARO_MODEL_BASE_URL":    server.URL + "/v1/",
				"PARATARO_OPS_CHANNEL":       tc.ops,
				"SLACK_ALLOWED_USERS":        "U1",
				"PARATARO_UNRELATED_SETTING": "ignored",
			}
			for _, key := range tc.drop {
				delete(values, key)
			}
			writeFile(t, filepath.Join(home, ".env"), envText(values))
			if tc.pid != "" {
				writeFile(t, filepath.Join(home, "gateway.pid"), tc.pid)
			}
			if tc.stopped {
				writeFile(t, filepath.Join(home, "parataro.stopped"), "")
			}
			var buf bytes.Buffer
			if code := run([]string{"status", home}, &buf); code != tc.wantExit {
				t.Errorf("exit = %d, want %d; output %s", code, tc.wantExit, buf.Bytes())
			}
			var got report
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("output is not JSON: %s", buf.Bytes())
			}
			slack, _ := got.Slack.(string)
			if slack != tc.wantSlack || got.Model != tc.wantModel || got.Gateway != tc.wantGateway || got.JevKey != tc.wantJev {
				t.Errorf("got slack=%q model=%q gateway=%q jev=%q", slack, got.Model, got.Gateway, got.JevKey)
			}
			if got.Stopped != tc.stopped {
				t.Errorf("stopped = %v, want %v", got.Stopped, tc.stopped)
			}
			if got.Meet != "not running" {
				t.Errorf("meet = %q", got.Meet)
			}
			if _, present := got.Patrols.(float64); present {
				t.Errorf("patrols emitted without cron/jobs.json")
			}
			posts := api.takePosts()
			if len(posts) != tc.wantPosts {
				t.Fatalf("posts = %d, want %d", len(posts), tc.wantPosts)
			}
			if tc.wantPosts > 0 {
				if posts[0]["channel"] != tc.ops || !strings.Contains(posts[0]["text"], "parataro の稼働確認で異常: ") {
					t.Errorf("alert = %v", posts[0])
				}
				var checks map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(posts[0]["text"], "parataro の稼働確認で異常: ")), &checks); err != nil {
					t.Errorf("alert text does not carry the checks JSON: %s", err)
				}
			}
		})
	}
}

// TestStatusFormat keeps the stdout JSON shaped like json.dumps(indent=1, ensure_ascii=False).
func TestStatusFormat(t *testing.T) {
	api := &fakeSlack{authCode: 200, authBody: `{"ok":true}`, modelCode: 200}
	api.server(t)
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".env"), envText(map[string]string{
		"SLACK_BOT_TOKEN": "fake-token", "PARATARO_MODEL_BASE_URL": "http://127.0.0.1:1",
		"PARATARO_JEV_API_KEY": "jev-key",
	}))
	var buf bytes.Buffer
	if code := run([]string{"status", home, "--hermes", "hermes"}, &buf); code != 1 {
		t.Fatalf("exit = %d", code)
	}
	out := buf.String()
	for _, want := range []string{
		"{\n \"jev_key\": \"configured (reachability not checked)\",\n \"slack\": \"ok\",\n \"model\": \"error: URLError\",\n" +
			" \"gateway\": \"not running\",\n \"stopped\": false,\n \"meet\": \"not running\"\n}\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not contain %q", out, want)
		}
	}
}

func TestStatusPatrols(t *testing.T) {
	api := &fakeSlack{authCode: 200, authBody: `{"ok":true}`, modelCode: 200}
	server := api.server(t)
	for _, tc := range []struct {
		name     string
		jobs     string
		wantExit int
		want     string
	}{{
		name: "failures and last run",
		jobs: `{"jobs":[{"name":"parataro patrol a","last_run_at":"2026-12-01T00:00:00Z","last_status":"error"},` +
			`{"name":"parataro patrol b","last_run_at":"2026-12-02<&>","last_status":"ok"},` +
			`{"name":"other job","last_run_at":"2026-12-03T00:00:00Z","last_status":"error"}]}`,
		wantExit: 1,
		want:     `"patrols": 2,` + "\n \"patrol_last_run\": \"2026-12-02<&>\",\n \"patrol_failures\": [\n  \"parataro patrol a\"\n ]",
	}, {
		name:     "no runs yet",
		jobs:     `[{"name":"parataro patrol a","last_status":"ok"}]`,
		wantExit: 0,
		want:     `"patrols": 1,` + "\n \"patrol_last_run\": null,\n \"patrol_failures\": []",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeFile(t, filepath.Join(home, ".env"), envText(map[string]string{
				"SLACK_BOT_TOKEN": "fake-token", "PARATARO_MODEL_BASE_URL": server.URL + "/v1",
				"PARATARO_MODEL_API_KEY": "model-key", "PARATARO_JEV_API_KEY": "jev-key",
			}))
			writeFile(t, filepath.Join(home, "gateway.pid"), fmt.Sprint(os.Getpid()))
			writeFile(t, filepath.Join(home, "cron", "jobs.json"), tc.jobs)
			var buf bytes.Buffer
			if code := run([]string{"status", home}, &buf); code != tc.wantExit {
				t.Fatalf("exit = %d, want %d; output %s", code, tc.wantExit, buf.Bytes())
			}
			if !strings.Contains(buf.String(), tc.want) {
				t.Errorf("output %s\n does not contain %s", buf.String(), tc.want)
			}
		})
	}
}

func TestStatusUsage(t *testing.T) {
	api := &fakeSlack{authCode: 200, authBody: `{"ok":true}`, modelCode: 200}
	server := api.server(t)
	home := t.TempDir()
	db := filepath.Join(home, "plugin-data", "parataro", "data.db")
	if err := os.MkdirAll(filepath.Dir(db), 0755); err != nil {
		t.Fatal(err)
	}
	if output, err := execSQLite(db, "PRAGMA journal_mode=WAL; CREATE TABLE usage_month (month TEXT, space TEXT, tokens_in INT, tokens_out INT)"); err != nil {
		t.Skipf("sqlite3 unavailable (%v: %s)", err, output)
	}
	month := time.Now().Format("2006-01")
	_, err := execSQLite(db, "INSERT INTO usage_month VALUES ('"+month+"','C1',10,5),('"+month+"','C1',1,1),"+
		"('"+month+"','C2',100,0),('1999-01','C1',999,999)")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".env"), envText(map[string]string{
		"SLACK_BOT_TOKEN": "fake-token", "PARATARO_MODEL_BASE_URL": server.URL + "/v1",
		"PARATARO_MODEL_API_KEY": "model-key",
	}))
	var buf bytes.Buffer
	if code := run([]string{"status", home}, &buf); code != 1 {
		t.Fatalf("exit = %d", code)
	}
	if want := "\"tokens_this_month\": 117,\n \"by_space\": {\n  \"C1\": 17,\n  \"C2\": 100\n }"; !strings.Contains(buf.String(), want) {
		t.Errorf("output %s\n does not contain %s", buf.String(), want)
	}
}

// execSQLite runs one statement through the sqlite3 CLI, like the status check does.
func execSQLite(db, statement string) (string, error) {
	out, err := exec.Command("sqlite3", db, statement).CombinedOutput()
	return string(out), err
}

func TestMeetStatus(t *testing.T) {
	home := t.TempDir()
	active := filepath.Join(home, "workspace", "meetings", ".active.json")
	script := func(body string) string {
		path := filepath.Join(t.TempDir(), "hermes")
		writeFile(t, path, "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("HERMES_LOG", log)
	for _, tc := range []struct {
		name, script, want string
		active             bool
	}{
		{"not active", script(`touch "$HERMES_LOG"`), "not running", false},
		{"alive", script(`echo "$HERMES_HOME" >> "$HERMES_LOG"; echo '{"reason":"","alive":true}'`), "active", true},
		{"dead", script(`echo '{"reason":"","alive":false}'`), "not running", true},
		{"no active meeting with a bad exit", script(`echo '{"reason":"no active meeting"}'; exit 5`), "not running", true},
		{"bad exit", script(`echo '{"reason":"","alive":true}'; exit 1`), "error: CalledProcessError", true},
		{"bad json", script(`echo 'oops'`), "error: JSONDecodeError", true},
		{"not an object", script(`echo '[]'`), "error: AttributeError", true},
		{"missing executable", filepath.Join(t.TempDir(), "absent"), "error: FileNotFoundError", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(active)
			if tc.active {
				writeFile(t, active, `{}`)
			}
			if got := meetStatus(home, tc.script); got != tc.want {
				t.Errorf("meet (active=%v) = %q, want %q", tc.active, got, tc.want)
			}
			if _, err := os.Stat(log); !tc.active && err == nil {
				t.Errorf("hermes ran without workspace/meetings/.active.json")
			}
		})
	}
	if raw, err := os.ReadFile(log); err != nil || strings.TrimSpace(string(raw)) != home {
		t.Errorf("hermes did not get HERMES_HOME=%s: %s", home, raw)
	}
}
