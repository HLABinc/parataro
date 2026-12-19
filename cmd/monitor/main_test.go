package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeFile(t *testing.T, home, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeState(t *testing.T, home string, at time.Time, gateway, slack string) {
	t.Helper()
	writeFile(t, home, "gateway_state.json", fmt.Sprintf(
		`{"pid":7,"start_time":1100,"updated_at":%q,"gateway_state":%q,"platforms":{"slack":{"state":%q}}}`,
		at.Format(time.RFC3339Nano), gateway, slack))
}

func TestOnce(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, pid, gateway, slack, wantGateway string
		age                                    time.Duration
		wantCode                               int
		stopped                                bool
	}{
		{"healthy", `{"pid":7,"start_time":1100}`, "running", "connected", "ok", 60 * time.Second, 0, false},
		{"legacy PID", `7`, "running", "connected", "ok", heartbeatTTL, 0, false},
		{"stale", `7`, "running", "connected", "heartbeat stale or invalid", heartbeatTTL + time.Second, 1, false},
		{"future", `7`, "running", "connected", "heartbeat stale or invalid", -2 * time.Minute, 1, false},
		{"no PID", ``, "running", "connected", "pid unavailable", 0, 1, false},
		{"bad PID", `0`, "running", "connected", "pid unavailable", 0, 1, false},
		{"PID changed", `8`, "running", "connected", "pid mismatch", 0, 1, false},
		{"PID reused", `{"pid":7,"start_time":1200}`, "running", "connected", "pid mismatch", 0, 1, false},
		{"shut down", `7`, "stopped", "connected", "not running", 0, 1, false},
		{"Slack retry", `7`, "running", "retrying", "ok", 0, 1, false},
		{"maintenance", `7`, "running", "disconnected", "ok", 0, 1, true},
		{"missing state", `7`, "", "", "state unavailable", 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.pid != "" {
				writeFile(t, home, "gateway.pid", tc.pid)
			}
			if tc.gateway != "" {
				writeState(t, home, now.Add(-tc.age), tc.gateway, tc.slack)
			}
			if tc.stopped {
				writeFile(t, home, "parataro.stopped", "")
			}
			var buf bytes.Buffer
			code := once(&buf, home, now)
			var s status
			if err := json.Unmarshal(buf.Bytes(), &s); err != nil {
				t.Fatal(err)
			}
			if code != tc.wantCode || s.Gateway != tc.wantGateway || s.Healthy != (tc.wantCode == 0) || s.Stopped != tc.stopped {
				t.Errorf("exit=%d, status=%s", code, buf.Bytes())
			}
		})
	}
}

func TestAlerts(t *testing.T) {
	home := t.TempDir()
	writeFile(t, home, "gateway.pid", "7")
	writeFile(t, home, ".env", " # SLACK_BOT_TOKEN=ignore\nSLACK_BOT_TOKEN=old\nAPP_TOKEN=unrelated\n SLACK_BOT_TOKEN = 'fake-bot=sent'\n")
	var rejected atomic.Bool
	// Each synchronous check sends at most one request.
	posted := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.Method != "POST" || r.URL.Path != "/api/chat.postMessage" ||
			r.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
			r.Header.Get("Authorization") != "Bearer fake-bot=sent" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["channel"] != "COPS" {
			t.Error("invalid Slack request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case posted <- body["text"]:
		default:
			t.Error("multiple posts in one check")
		}
		if rejected.Load() {
			fmt.Fprint(w, `{"ok":false,"error":"fake-bot=sent"}`)
		} else {
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	defer server.Close()
	watch := &watchdog{home: home, channel: "COPS", client: server.Client(), endpoint: server.URL + "/api/chat.postMessage"}
	check := func(at time.Time, want string, fail bool) {
		t.Helper()
		rejected.Store(fail)
		err := watch.check(context.Background(), at)
		if (err != nil) != fail || (err != nil && err.Error() != "Slack did not accept the message") {
			t.Fatalf("wrong result for fail=%v", fail)
		}
		var got string
		select {
		case got = <-posted:
		default:
		}
		if (want == "" && got != "") || (want != "" && !strings.Contains(got, want)) {
			t.Errorf("got alert %q, want %q", got, want)
		}
	}
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	writeState(t, home, start, "running", "connected")
	check(start, "", false)
	writeFile(t, home, "parataro.stopped", "")
	check(start.Add(3*time.Minute), "", false)
	if err := os.Remove(filepath.Join(home, "parataro.stopped")); err != nil {
		t.Fatal(err)
	}
	check(start.Add(4*time.Minute), "異常", true) // Slack API errors are retried on the next check.
	down := start.Add(5 * time.Minute)
	check(down, "heartbeat stale", false)
	check(down.Add(6*time.Hour-time.Minute), "", false)
	check(down.Add(6*time.Hour), "継続中", false)
	check(down.Add(6*time.Hour+time.Minute), "", false)
	up := down.Add(7 * time.Hour)
	writeState(t, home, up, "running", "connected")
	writeFile(t, home, "parataro.stopped", "")
	check(up, "", false)
	if err := os.Remove(filepath.Join(home, "parataro.stopped")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, home, ".env", `SLACK_BOT_TOKEN="fake-bot=sent"`)
	check(up.Add(time.Minute), "復旧", false)
	check(up.Add(2*time.Minute), "", false)
	writeState(t, home, up.Add(3*time.Minute), "running", "retrying")
	check(up.Add(3*time.Minute), "Slack=not connected", false)
}
