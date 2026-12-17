package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HLABinc/parataro/internal/parataro"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// macOS limits Unix socket paths to ~104 bytes, so use a short /tmp directory.
func testDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func testSocket(t *testing.T) string {
	t.Helper()
	return filepath.Join(testDir(t), "s.sock")
}

func waitSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", path, 100*time.Millisecond); err == nil {
			c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("socket %s did not open", path)
}

func unixClient(t *testing.T, path string) *http.Client {
	t.Helper()
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

type runningServer struct {
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
}

func startServer(t *testing.T, socket string, handler http.Handler) *runningServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rs := &runningServer{cancel: cancel, done: make(chan error, 1)}
	go func() { rs.done <- serve(ctx, serverConfig{socketPath: socket, handler: handler}, discardLogger()) }()
	t.Cleanup(func() { _ = rs.wait() })
	waitSocket(t, socket)
	return rs
}

func (rs *runningServer) wait() error {
	rs.once.Do(func() {
		rs.cancel()
		select {
		case rs.err = <-rs.done:
		case <-time.After(3 * time.Second):
			rs.err = errors.New("server did not stop")
		}
	})
	return rs.err
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
}

func TestSocketModeAndGracefulShutdown(t *testing.T) {
	socket := testSocket(t)
	rs := startServer(t, socket, okHandler())
	fi, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v, want socket 0600", fi.Mode())
	}
	client := unixClient(t, socket)
	resp, err := client.Post("http://unix/ping", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("response = %d %q", resp.StatusCode, body)
	}
	if err := rs.wait(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left behind after shutdown: %v", err)
	}
}

func TestSecondInstanceRefused(t *testing.T) {
	socket := testSocket(t)
	startServer(t, socket, okHandler())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := serve(ctx, serverConfig{socketPath: socket, handler: okHandler()}, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "already served") {
		t.Fatalf("second serve error = %v, want already served", err)
	}
	client := unixClient(t, socket)
	resp, err := client.Post("http://unix/ping", "text/plain", nil)
	if err != nil {
		t.Fatalf("first server stopped answering: %v", err)
	}
	resp.Body.Close()
}

func TestStaleSocketReplacedAndNonSocketRefused(t *testing.T) {
	socket := testSocket(t)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket not left behind: %v %v", fi, err)
	}
	rs := startServer(t, socket, okHandler())
	client := unixClient(t, socket)
	resp, err := client.Post("http://unix/ping", "text/plain", nil)
	if err != nil {
		t.Fatalf("replacement server failed: %v", err)
	}
	resp.Body.Close()
	if err := rs.wait(); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(filepath.Dir(socket), "keep")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = serve(context.Background(), serverConfig{socketPath: file, handler: okHandler()}, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("non-socket error = %v, want not a socket", err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatalf("non-socket file changed: %q %v", data, err)
	}
}

func TestSocketPathSymlinkRefused(t *testing.T) {
	dir := testDir(t)
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "s.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	err := serve(context.Background(), serverConfig{socketPath: link, handler: okHandler()}, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("symlink socket path error = %v, want not a socket", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("symlink target changed: %q %v", data, err)
	}
}

func TestSocketParentDirectoryChecks(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		base := testDir(t)
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		socket := filepath.Join(linkDir, "s.sock")
		err := serve(context.Background(), serverConfig{socketPath: socket, handler: okHandler()}, discardLogger())
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink parent error = %v, want symlink rejection", err)
		}
		if _, lerr := os.Lstat(filepath.Join(realDir, "s.sock")); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("socket created through symlink parent: %v", lerr)
		}
	})
	for _, mode := range []os.FileMode{0o770, 0o777} {
		t.Run(fmt.Sprintf("mode-%04o", mode), func(t *testing.T) {
			dir := filepath.Join(testDir(t), "parent")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			socket := filepath.Join(dir, "s.sock")
			err := serve(context.Background(), serverConfig{socketPath: socket, handler: okHandler()}, discardLogger())
			if err == nil || !strings.Contains(err.Error(), "writable") || !strings.Contains(err.Error(), "chmod go-w") {
				t.Fatalf("writable parent error = %v, want writable fix message", err)
			}
			if _, lerr := os.Lstat(socket); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf("socket created under writable parent: %v", lerr)
			}
		})
	}
	t.Run("foreign owner", func(t *testing.T) {
		if os.Getuid() != 0 {
			t.Skip("requires root to chown a directory")
		}
		dir := filepath.Join(testDir(t), "parent")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, 1, 1); err != nil {
			t.Fatal(err)
		}
		socket := filepath.Join(dir, "s.sock")
		err := serve(context.Background(), serverConfig{socketPath: socket, handler: okHandler()}, discardLogger())
		if err == nil || !strings.Contains(err.Error(), "owned by uid") {
			t.Fatalf("foreign-owned parent error = %v, want ownership rejection", err)
		}
	})
}

func TestConcurrentStartOnlyOneWinner(t *testing.T) {
	const (
		attempts = 8
		rounds   = 8
	)
	for round := 0; round < rounds; round++ {
		socket := testSocket(t)
		stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		stale.SetUnlinkOnClose(false)
		if err := stale.Close(); err != nil {
			t.Fatal(err)
		}

		type attemptResult struct {
			ln  net.Listener
			err error
		}
		start := make(chan struct{})
		results := make(chan attemptResult, attempts)
		for i := 0; i < attempts; i++ {
			go func() {
				<-start
				ln, err := listenUnix(socket)
				results <- attemptResult{ln: ln, err: err}
			}()
		}
		close(start)
		var winners []net.Listener
		var losers []error
		for i := 0; i < attempts; i++ {
			r := <-results
			if r.err == nil {
				winners = append(winners, r.ln)
			} else {
				losers = append(losers, r.err)
			}
		}
		if len(winners) != 1 {
			for _, ln := range winners {
				_ = ln.Close()
			}
			t.Fatalf("round %d: %d winners, want 1 (losers: %v)", round, len(winners), losers)
		}
		for _, err := range losers {
			if err == nil || !strings.Contains(err.Error(), "already served") {
				_ = winners[0].Close()
				t.Fatalf("round %d: loser error = %v, want already served", round, err)
			}
		}
		if fi, err := os.Lstat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
			_ = winners[0].Close()
			t.Fatalf("round %d: winner socket missing: fi=%v err=%v", round, fi, err)
		}
		accepted := make(chan net.Conn, 1)
		acceptErr := make(chan error, 1)
		go func() {
			c, err := winners[0].Accept()
			if err != nil {
				acceptErr <- err
				return
			}
			accepted <- c
		}()
		c, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			_ = winners[0].Close()
			t.Fatalf("round %d: dial winner: %v", round, err)
		}
		select {
		case ac := <-accepted:
			_ = ac.Close()
		case err := <-acceptErr:
			_ = c.Close()
			_ = winners[0].Close()
			t.Fatalf("round %d: accept winner: %v", round, err)
		case <-time.After(2 * time.Second):
			_ = c.Close()
			_ = winners[0].Close()
			t.Fatalf("round %d: accept winner timed out", round)
		}
		_ = c.Close()
		if err := winners[0].Close(); err != nil {
			t.Fatalf("round %d: close winner: %v", round, err)
		}
	}
}

func TestContextErrorStatusBefore200(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		status  int
		wantErr string
	}{
		{
			name: "deadline exceeded",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			status:  http.StatusGatewayTimeout,
			wantErr: "request timed out",
		},
		{
			name: "canceled",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			status:  http.StatusServiceUnavailable,
			wantErr: "request cancelled",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := newToolHandler(&parataro.Core{}, time.Second, defaultMaxRequestBytes, discardLogger())
			ctx, cancel := tc.ctx()
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "/tool",
				strings.NewReader(`{"tool":"parataro_canvas_read","args":{"canvas_id":"F1"}}`))
			req = req.WithContext(ctx)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var got map[string]any
			_ = json.NewDecoder(rec.Body).Decode(&got)
			if rec.Code != tc.status || got["error"] != tc.wantErr {
				t.Fatalf("response = %d %v, want %d %q", rec.Code, got, tc.status, tc.wantErr)
			}
		})
	}
}

func TestSlowRequestBodyTimesOut(t *testing.T) {
	socket := testSocket(t)
	handler := newToolHandler(&parataro.Core{}, 200*time.Millisecond, defaultMaxRequestBytes, discardLogger())
	startServer(t, socket, handler)
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST /tool HTTP/1.1\r\nHost: unix\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"tool\":"); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("slow body response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d body=%s, want 408", resp.StatusCode, body)
	}
}

func TestOversizedAndUnsupportedToolsRejected(t *testing.T) {
	socket := testSocket(t)
	handler := newToolHandler(&parataro.Core{}, time.Second, 1024, discardLogger())
	startServer(t, socket, handler)
	client := unixClient(t, socket)

	big := `{"tool":"` + strings.Repeat("x", 4096) + `"}`
	resp, err := client.Post("http://unix/tool", "application/json", strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || got["error"] != "request too large" {
		t.Fatalf("oversized response = %d %v", resp.StatusCode, got)
	}

	resp, err = client.Post("http://unix/tool", "application/json",
		strings.NewReader(`{"tool":"parataro_patrol_set","args":{"every_minutes":30}}`))
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || got["error"] != "unsupported tool" {
		t.Fatalf("side-effecting tool response = %d %v", resp.StatusCode, got)
	}
}

func TestRequestTimeout(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer slow.Close()
	core := &parataro.Core{Slack: &parataro.SlackClient{BaseURL: slow.URL + "/api", Token: "fixture-token"}}
	socket := testSocket(t)
	handler := newToolHandler(core, 100*time.Millisecond, defaultMaxRequestBytes, discardLogger())
	startServer(t, socket, handler)
	client := unixClient(t, socket)
	start := time.Now()
	resp, err := client.Post("http://unix/tool", "application/json",
		strings.NewReader(`{"tool":"parataro_user_email","args":{"user_id":"U1"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout || got["error"] != "request timed out" {
		t.Fatalf("timeout response = %d %v", resp.StatusCode, got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}

func TestShutdownCancelsInFlight(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(started)
			<-r.Context().Done()
			close(canceled)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	socket := testSocket(t)
	rs := startServer(t, socket, handler)
	client := unixClient(t, socket)
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := client.Post("http://unix/slow", "text/plain", nil)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	if err := rs.wait(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request was not canceled on shutdown")
	}
	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not return")
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestHandlerLogsNoArgsOrBodies(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	handler := newToolHandler(&parataro.Core{}, time.Second, defaultMaxRequestBytes, logger)
	req := httptest.NewRequest(http.MethodPost, "/tool?token=SECRET_QUERY",
		strings.NewReader(`{"tool":"SECRET_TOOL","args":{"text":"SECRET_BODY"},"context":{"session_id":"SECRET_SESSION"}}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	logs := buf.String()
	for _, secret := range []string{"SECRET_QUERY", "SECRET_BODY", "SECRET_SESSION", "SECRET_TOOL"} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs leaked %q: %s", secret, logs)
		}
	}
}

type toolsParityFile struct {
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
		Context *parataro.CallContext
		Result  map[string]any
		Slack   []struct {
			Method   string
			Form     bool
			Params   map[string]any
			Response map[string]any
		}
	}
}

func loadToolsParityFile(t *testing.T) toolsParityFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "parataro", "testdata", "tools_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f toolsParityFile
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

func sameJSON(t *testing.T, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("encode got: %v", err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("encode want: %v", err)
	}
	if string(g) != string(w) {
		t.Errorf("got %s, want %s", g, w)
	}
}

func TestHTTPToolsParity(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	f := loadToolsParityFile(t)
	sec := math.Floor(f.Now)
	now := time.Unix(int64(sec), int64(math.Round((f.Now-sec)*1e9)))
	for k, v := range f.Env {
		t.Setenv(k, v)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			store, err := parataro.OpenStore(filepath.Join(t.TempDir(), "data.db"))
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range f.Setup {
				if _, err := store.X(context.Background(), stmt.SQL, stmt.Args...); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			var calls atomic.Int32
			slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			}))
			t.Cleanup(slackSrv.Close)
			core := &parataro.Core{
				Slack: &parataro.SlackClient{BaseURL: slackSrv.URL + "/api", Token: "fixture-token"},
				Store: store,
				Now:   func() time.Time { return now },
			}
			socket := testSocket(t)
			handler := newToolHandler(core, 5*time.Second, defaultMaxRequestBytes, discardLogger())
			startServer(t, socket, handler)
			client := unixClient(t, socket)
			payload, err := json.Marshal(parataro.ToolRequest{Tool: c.Tool, Args: c.Args, Context: c.Context})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Post("http://unix/tool", "application/json", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			dec := json.NewDecoder(resp.Body)
			dec.UseNumber()
			decodeErr := dec.Decode(&got)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || decodeErr != nil {
				t.Fatalf("HTTP status=%d decode=%v body=%v", resp.StatusCode, decodeErr, got)
			}
			if n := int(calls.Load()); n != len(c.Slack) {
				t.Errorf("Slack calls = %d, want %d", n, len(c.Slack))
			}
			sameJSON(t, got, localizeExpected(c.Result, ""))
		})
	}
}

func postRPC(t *testing.T, client *http.Client, body string) (int, map[string]any) {
	t.Helper()
	resp, err := client.Post("http://unix/rpc", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&got); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, got
}

func TestRPCHappyPathOverUnixSocket(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	store, err := parataro.OpenStore(filepath.Join(testDir(t), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartRun("r1", "message", map[string]any{"kind": "dm"}, nil); err != nil {
		t.Fatal(err)
	}
	socket := testSocket(t)
	startServer(t, socket, newToolHandler(&parataro.Core{Store: store}, 5*time.Second, defaultMaxRequestBytes, discardLogger()))
	client := unixClient(t, socket)

	status, got := postRPC(t, client, `{"op":"add_tool","args":{"run_id":"r1","tool":"search"}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%v, want 200", status, got)
	}
	sameJSON(t, got, map[string]any{"ok": true})
	row, err := store.One(context.Background(), "SELECT tools FROM runs WHERE id=?", "r1")
	if err != nil || row["tools"] != `["search"]` {
		t.Fatalf("tools row = %v err=%v", row, err)
	}

	status, got = postRPC(t, client, `{"op":"patrol_upsert","args":{"job_id":"j1","every_minutes":7,"watermark":"123.000000"},"context":{"space":"C1","requester":"U1","can_post_to_space":true}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%v, want 200", status, got)
	}
	sameJSON(t, got, map[string]any{"ok": true, "job_id": "j1", "every_minutes": 7})
	row, err = store.One(context.Background(), "SELECT every_minutes, watermark, created_by FROM patrols WHERE space=?", "C1")
	if err != nil || row == nil {
		t.Fatalf("patrol row = %v err=%v", row, err)
	}
	sameJSON(t, row, map[string]any{"every_minutes": 7, "watermark": "123.000000", "created_by": "U1"})

	status, got = postRPC(t, client, `{"op":"add_tool","args":{"run_id":""}}`)
	if status != http.StatusOK || got["ok"] != false {
		t.Fatalf("domain failure = %d %v, want 200 ok false", status, got)
	}
	if msg, _ := got["error"].(string); !strings.Contains(msg, "invalid run_id") {
		t.Fatalf("error = %q, want invalid run_id", msg)
	}
}

func TestRPCUnknownOp(t *testing.T) {
	socket := testSocket(t)
	startServer(t, socket, newToolHandler(&parataro.Core{}, time.Second, defaultMaxRequestBytes, discardLogger()))
	client := unixClient(t, socket)
	for _, body := range []string{`{"op":"no_such_op","args":{}}`, `{}`} {
		status, got := postRPC(t, client, body)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d body=%v, want 400", status, got)
		}
		sameJSON(t, got, map[string]any{"ok": false, "error": "unsupported rpc op"})
	}
}

func TestRPCOversizedRequest(t *testing.T) {
	socket := testSocket(t)
	handler := newToolHandler(&parataro.Core{}, time.Second, 1024, discardLogger())
	startServer(t, socket, handler)
	client := unixClient(t, socket)
	big := `{"op":"add_tool","args":{"run_id":"` + strings.Repeat("x", 4096) + `"}}`
	status, got := postRPC(t, client, big)
	if status != http.StatusRequestEntityTooLarge || got["ok"] != false || got["error"] != "request too large" {
		t.Fatalf("oversized response = %d %v", status, got)
	}
}

func TestRPCSlowRequestBody(t *testing.T) {
	socket := testSocket(t)
	handler := newToolHandler(&parataro.Core{}, 200*time.Millisecond, defaultMaxRequestBytes, discardLogger())
	startServer(t, socket, handler)
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST /rpc HTTP/1.1\r\nHost: unix\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"op\":"); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("slow body response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d body=%s, want 408", resp.StatusCode, body)
	}
}

type rpcBlockingStore struct {
	parataro.Store
}

func (s *rpcBlockingStore) One(ctx context.Context, _ string, _ ...any) (parataro.StoreRow, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRPCDeadlineAndCancelStatus(t *testing.T) {
	t.Run("deadline over unix socket", func(t *testing.T) {
		socket := testSocket(t)
		handler := newToolHandler(&parataro.Core{Store: &rpcBlockingStore{}}, 100*time.Millisecond, defaultMaxRequestBytes, discardLogger())
		startServer(t, socket, handler)
		client := unixClient(t, socket)
		start := time.Now()
		status, got := postRPC(t, client, `{"op":"patrol_get","context":{"space":"C1","can_post_to_space":true}}`)
		if status != http.StatusGatewayTimeout || got["ok"] != false || got["error"] != "request timed out" {
			t.Fatalf("timeout response = %d %v, want 504", status, got)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("timeout took %v", elapsed)
		}
	})
	t.Run("pre-expired context", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			ctx    func() (context.Context, context.CancelFunc)
			status int
			err    string
		}{
			{"deadline", func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			}, http.StatusGatewayTimeout, "request timed out"},
			{"canceled", func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			}, http.StatusServiceUnavailable, "request cancelled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				handler := newToolHandler(&parataro.Core{}, time.Second, defaultMaxRequestBytes, discardLogger())
				ctx, cancel := tc.ctx()
				defer cancel()
				req := httptest.NewRequest(http.MethodPost, "/rpc",
					strings.NewReader(`{"op":"patrol_get","context":{"space":"C1","can_post_to_space":true}}`))
				req = req.WithContext(ctx)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				var got map[string]any
				_ = json.NewDecoder(rec.Body).Decode(&got)
				if rec.Code != tc.status || got["ok"] != false || got["error"] != tc.err {
					t.Fatalf("response = %d %v, want %d %q", rec.Code, got, tc.status, tc.err)
				}
			})
		}
	})
}

func TestRPCLogsNoBodies(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	handler := newToolHandler(&parataro.Core{}, time.Second, defaultMaxRequestBytes, logger)
	req := httptest.NewRequest(http.MethodPost, "/rpc?token=SECRET_QUERY",
		strings.NewReader(`{"op":"SECRET_OP","args":{"text":"SECRET_BODY"},"context":{"session_id":"SECRET_SESSION"}}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	logs := buf.String()
	for _, secret := range []string{"SECRET_QUERY", "SECRET_BODY", "SECRET_SESSION", "SECRET_OP"} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs leaked %q: %s", secret, logs)
		}
	}
}
