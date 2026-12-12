package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func usersServer(t *testing.T, pages []string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.list" || r.Header.Get("Authorization") != "Bearer fake-token" {
			t.Errorf("unexpected request %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		if limit := r.URL.Query().Get("limit"); limit != "200" {
			t.Errorf("limit = %q", limit)
		}
		mu.Lock()
		page := requests
		requests++
		mu.Unlock()
		if page >= len(pages) {
			t.Errorf("users.list called %d times for %d pages", requests, len(pages))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, pages[page])
	}))
	old := slackAPI
	slackAPI = server.URL
	t.Cleanup(func() {
		slackAPI = old
		server.Close()
	})
	return server
}

func TestAllowlist(t *testing.T) {
	usersServer(t, []string{
		`{"ok":true,"members":[{"id":"U1"},{"id":"U2","deleted":true},{"id":"U3","is_bot":true},
		 {"id":"U4","is_restricted":true},{"id":"USLACKBOT"}],"response_metadata":{"next_cursor":"c2"}}`,
		`{"ok":true,"members":[{"id":"U5"},{"id":"U6","is_bot":true}],"response_metadata":{"next_cursor":""}}`,
	})
	home := t.TempDir()
	envPath := filepath.Join(home, ".env")
	writeFile(t, envPath, "SLACK_BOT_TOKEN=fake-token\nPARATARO_ADMINS=none\n\nSLACK_ALLOWED_USERS=OLD,USLACKBOT\nPARATARO_OPS_CHANNEL=\n")
	if err := os.Chmod(envPath, 0644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if code := run([]string{"allowlist", home}, &buf); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if want := "allowlist: 2 users\n"; buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "SLACK_BOT_TOKEN=fake-token\nPARATARO_ADMINS=none\n\nPARATARO_OPS_CHANNEL=\nSLACK_ALLOWED_USERS=U1,U5\n"
	if string(raw) != want {
		t.Errorf(".env = %q, want %q", raw, want)
	}
	info, err := os.Stat(envPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != ".env" {
			t.Errorf("leftover file %s", entry.Name())
		}
	}
}

func TestAllowlistPaginatesOnce(t *testing.T) {
	// A single page without a cursor must not ask for a second one.
	usersServer(t, []string{`{"ok":true,"members":[{"id":"U1"}],"response_metadata":{}}`})
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".env"), "SLACK_BOT_TOKEN=fake-token\n")
	var buf bytes.Buffer
	if code := run([]string{"allowlist", home}, &buf); code != 0 {
		t.Fatalf("exit = %d", code)
	}
}

func TestAllowlistFailure(t *testing.T) {
	usersServer(t, []string{`{"ok":false,"error":"ratelimited"}`})
	home := t.TempDir()
	envPath := filepath.Join(home, ".env")
	before := "SLACK_BOT_TOKEN=fake-token\nSLACK_ALLOWED_USERS=U1\n"
	writeFile(t, envPath, before)
	var stdout bytes.Buffer
	if code := run([]string{"allowlist", home}, &stdout); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if raw, err := os.ReadFile(envPath); err != nil || string(raw) != before {
		t.Errorf(".env changed: %q", raw)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestMeetPinned(t *testing.T) {
	const sha = "f814c83d070944b376f16b20379867d64cef3d4b"
	for _, tc := range []struct {
		name     string
		metadata string
		plugin   bool
		want     bool
	}{
		{"pinned", `{"google-meet":{"revision":"` + sha + `","pinned":true}}`, true, true},
		{"revision mismatch", `{"google-meet":{"revision":"other","pinned":true}}`, true, false},
		{"not pinned", `{"google-meet":{"revision":"` + sha + `","pinned":false}}`, true, false},
		{"pinned as a string", `{"google-meet":{"revision":"` + sha + `","pinned":"true"}}`, true, false},
		{"plugin.yaml missing", `{"google-meet":{"revision":"` + sha + `","pinned":true}}`, false, false},
		{"no metadata entry", `{"other":{}}`, true, false},
		{"broken metadata", `not json`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugins := t.TempDir()
			writeFile(t, filepath.Join(plugins, ".install-metadata.json"), tc.metadata)
			if tc.plugin {
				writeFile(t, filepath.Join(plugins, "google-meet", "plugin.yaml"), "name: google-meet\n")
			}
			if got := meetPinned(plugins, sha); got != tc.want {
				t.Errorf("meetPinned = %v, want %v", got, tc.want)
			}
			if code := run([]string{"meet-pinned", plugins, sha}, &bytes.Buffer{}); (code == 0) != tc.want {
				t.Errorf("exit = %d, want pinned=%v", code, tc.want)
			}
		})
	}
	missing := t.TempDir()
	if meetPinned(missing, sha) {
		t.Error("meetPinned without .install-metadata.json = true")
	}
}

func TestStopResume(t *testing.T) {
	home := t.TempDir()
	log := filepath.Join(t.TempDir(), "log")
	hermes := filepath.Join(t.TempDir(), "hermes")
	writeFile(t, hermes, "#!/bin/sh\necho \"$@\" >> \"$HERMES_LOG\"\n")
	if err := os.Chmod(hermes, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERMES_BIN", hermes)
	t.Setenv("HERMES_LOG", log)
	marker := filepath.Join(home, "parataro.stopped")
	active := filepath.Join(home, "workspace", "meetings", ".active.json")

	var buf bytes.Buffer
	if code := run([]string{"stop", home}, &buf); code != 0 {
		t.Fatalf("stop exit = %d", code)
	}
	if buf.String() != "stopped (投稿・起床を止めました)\n" {
		t.Errorf("stop output = %q", buf.String())
	}
	if !exists(marker) {
		t.Error("stop did not create parataro.stopped")
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("stop ran hermes without an active meeting")
	}

	writeFile(t, active, `{}`)
	buf.Reset()
	if code := run([]string{"stop", home}, &buf); code != 0 {
		t.Fatalf("stop exit = %d", code)
	}
	if raw, err := os.ReadFile(log); err != nil || strings.TrimSpace(string(raw)) != "meet stop" {
		t.Errorf("hermes call = %q, %v", raw, err)
	}

	buf.Reset()
	if code := run([]string{"resume", home}, &buf); code != 0 {
		t.Fatalf("resume exit = %d", code)
	}
	if buf.String() != "resumed\n" || exists(marker) {
		t.Errorf("resume output = %q, marker still there: %v", buf.String(), exists(marker))
	}
	if code := run([]string{"resume", home}, &buf); code != 0 {
		t.Errorf("resume without a marker exit = %d", code)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"status"}, {"allowlist"}, {"stop", "a", "b"}, {"meet-pinned", "a"}} {
		var buf bytes.Buffer
		if code := run(args, &buf); code != 2 || buf.Len() != 0 {
			t.Errorf("run(%v) = %d, want usage exit 2", args, code)
		}
	}
}
