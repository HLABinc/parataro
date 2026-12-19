package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HLABinc/parataro/internal/parataro"
)

func TestSweepLoop(t *testing.T) {
	home := t.TempDir()
	docs := filepath.Join(home, "cache", "documents")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(docs, "old.txt")
	fresh := filepath.Join(docs, "fresh.txt")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	expired := time.Now().Add(-parataro.FilesSweepMaxAge - time.Minute)
	if err := os.Chtimes(old, expired, expired); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	files := &parataro.Files{Home: home}
	done := make(chan struct{})
	go func() {
		sweepLoop(ctx, files, 50*time.Millisecond, discardLogger())
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	waitGone := func(p, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := os.Stat(p)
			if os.IsNotExist(err) {
				return
			}
			if err != nil {
				t.Fatalf("%s: stat %s: %v", what, p, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s was not deleted", what, p)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	waitGone(old, "initial sweep")
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file removed by initial sweep: %v", err)
	}

	second := filepath.Join(docs, "second.txt")
	if err := os.WriteFile(second, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(second, expired, expired); err != nil {
		t.Fatal(err)
	}
	waitGone(second, "periodic sweep")
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file removed by periodic sweep: %v", err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sweepLoop did not return after cancel")
	}
}

func TestParseMonthlyTokenCap(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
		bad  bool
	}{
		{"1000", 1000, false},
		{" 42 ", 42, false},
		{"", 0, false},
		{"  ", 0, false},
		{"0", 0, false},
		{"-5", 0, false},
		{"abc", 0, true},
		{"1.5", 0, true},
	} {
		got, err := parseMonthlyTokenCap(tc.raw)
		if got != tc.want || (err != nil) != tc.bad {
			t.Errorf("parseMonthlyTokenCap(%q) = %d, %v; want %d, bad=%t", tc.raw, got, err, tc.want, tc.bad)
		}
		if err != nil && strings.Contains(err.Error(), tc.raw) && tc.raw != "" {
			t.Errorf("parseMonthlyTokenCap(%q) error leaks input value: %v", tc.raw, err)
		}
	}
}

func TestBuildLakeResolver(t *testing.T) {
	const token = "test-lake-token-value"
	t.Setenv("LAKE_MCP_URL", "   ")
	t.Setenv("LAKE_MCP_TOKEN", token)
	if r := buildLakeResolver(&parataro.SlackClient{}); r != nil {
		t.Fatal("empty LAKE_MCP_URL should leave Lake nil")
	}

	t.Setenv("LAKE_MCP_URL", " http://lake.example/mcp ")
	r := buildLakeResolver(&parataro.SlackClient{})
	if r == nil {
		t.Fatal("configured LAKE_MCP_URL should build a Lake resolver")
	}
	if r.URL != "http://lake.example/mcp" {
		t.Fatalf("Lake URL = %q, want trimmed URL", r.URL)
	}
	if r.Token != token {
		t.Fatal("Lake token was not wired from LAKE_MCP_TOKEN")
	}
	if r.Slack == nil {
		t.Fatal("Lake Slack bridge is nil")
	}
	_, err := r.Slack(context.Background(), "auth.test", map[string]string{})
	if err == nil {
		t.Fatal("Slack bridge should fail without a Slack token")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("Slack bridge error leaked the Lake token")
	}
}
