package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeEnvHome(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestLoadEnvParsing(t *testing.T) {
	home := writeEnvHome(t, `
# full-line comment
   # indented comment

SLACK_BOT_TOKEN=plain
EMPTY=
export PARATARO_OPS_CHANNEL=C123
  export   SPACED=value with spaces  
WITH_EQUALS=a=b=c
  PADDED_KEY  =  padded value  
INLINE=value # comment
INLINE_TAB=value	# comment
INLINE_MULTI=a # b # c
INLINE_HASH=has#hash
EMPTY_COMMENT= # comment
DUP=first
DUP=second
NO_EQUALS_LINE
=missing-key
`)
	for key, value := range map[string]string{
		"SLACK_BOT_TOKEN":      "old-token",
		"EMPTY":                "old-empty",
		"PARATARO_OPS_CHANNEL": "",
		"SPACED":               "",
		"WITH_EQUALS":          "",
		"PADDED_KEY":           "",
		"INLINE":               "old",
		"INLINE_TAB":           "old",
		"INLINE_MULTI":         "old",
		"INLINE_HASH":          "old",
		"EMPTY_COMMENT":        "old",
		"DUP":                  "",
		"NO_EQUALS_LINE":       "untouched",
	} {
		t.Setenv(key, value)
	}
	if err := loadEnv(home); err != nil {
		t.Fatalf("loadEnv: %v", err)
	}
	want := map[string]string{
		"SLACK_BOT_TOKEN":      "plain",
		"EMPTY":                "",
		"PARATARO_OPS_CHANNEL": "C123",
		"SPACED":               "value with spaces",
		"WITH_EQUALS":          "a=b=c",
		"PADDED_KEY":           "padded value",
		"INLINE":               "value",
		"INLINE_TAB":           "value",
		"INLINE_MULTI":         "a",
		"INLINE_HASH":          "has#hash",
		"EMPTY_COMMENT":        "",
		"DUP":                  "second",
		"NO_EQUALS_LINE":       "untouched",
	}
	for key, value := range want {
		got := os.Getenv(key)
		if got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	if _, ok := os.LookupEnv("EMPTY"); !ok {
		t.Error("EMPTY should still be present with an empty value")
	}
	if _, ok := os.LookupEnv("missing-key"); ok {
		t.Error("line without a key should be ignored")
	}
}

func TestLoadEnvBOM(t *testing.T) {
	home := writeEnvHome(t, "\xef\xbb\xbfSLACK_BOT_TOKEN=bom-token\nNEXT=value\n")
	t.Setenv("SLACK_BOT_TOKEN", "old")
	t.Setenv("NEXT", "old")
	if err := loadEnv(home); err != nil {
		t.Fatalf("loadEnv: %v", err)
	}
	if got := os.Getenv("SLACK_BOT_TOKEN"); got != "bom-token" {
		t.Errorf("SLACK_BOT_TOKEN = %q, want bom-token", got)
	}
	if got := os.Getenv("NEXT"); got != "value" {
		t.Errorf("NEXT = %q, want value", got)
	}
}

func TestLoadEnvQuotes(t *testing.T) {
	home := writeEnvHome(t, `
DOUBLE="double value"
SINGLE='single value'
QUOTED_SPACE="  padded inside  "
HASH="a # b"
HASH_COMMENT="a # b" # trailing comment
MISMATCHED="not closed
MISMATCHED_SINGLE='not closed
INNER='a'b'
`)
	for key := range map[string]string{
		"DOUBLE": "old", "SINGLE": "old", "QUOTED_SPACE": "old",
		"HASH": "old", "HASH_COMMENT": "old", "MISMATCHED": "old",
		"MISMATCHED_SINGLE": "old", "INNER": "old",
	} {
		t.Setenv(key, "old")
	}
	if err := loadEnv(home); err != nil {
		t.Fatalf("loadEnv: %v", err)
	}
	want := map[string]string{
		"DOUBLE":            "double value",
		"SINGLE":            "single value",
		"QUOTED_SPACE":      "  padded inside  ",
		"HASH":              "a # b",
		"HASH_COMMENT":      "a # b",
		"MISMATCHED":        "old", // mismatched quotes are ignored
		"MISMATCHED_SINGLE": "old",
		"INNER":             "old",
	}
	for key, value := range want {
		if got := os.Getenv(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
}

func TestLoadEnvMissingFile(t *testing.T) {
	t.Setenv("PARATARO_CORE_TEST_KEEP", "kept")
	if err := loadEnv(t.TempDir()); err != nil {
		t.Fatalf("missing .env should be ignored: %v", err)
	}
	if got := os.Getenv("PARATARO_CORE_TEST_KEEP"); got != "kept" {
		t.Errorf("env changed without .env: %q", got)
	}
	if err := loadEnv(""); err != nil {
		t.Fatalf("empty HERMES_HOME should be ignored: %v", err)
	}
}

func TestLoadEnvProtected(t *testing.T) {
	home := writeEnvHome(t, "HERMES_HOME=/wrong/home\nPARATARO_CORE_SOCKET=/wrong/sock\nSLACK_BOT_TOKEN=from-file\n")
	t.Setenv("HERMES_HOME", "/real/home")
	t.Setenv("PARATARO_CORE_SOCKET", "/real/sock")
	t.Setenv("SLACK_BOT_TOKEN", "old")
	if err := loadEnv(home); err != nil {
		t.Fatalf("loadEnv: %v", err)
	}
	if got := os.Getenv("HERMES_HOME"); got != "/real/home" {
		t.Errorf("HERMES_HOME = %q, want /real/home", got)
	}
	if got := os.Getenv("PARATARO_CORE_SOCKET"); got != "/real/sock" {
		t.Errorf("PARATARO_CORE_SOCKET = %q, want /real/sock", got)
	}
	if got := os.Getenv("SLACK_BOT_TOKEN"); got != "from-file" {
		t.Errorf("SLACK_BOT_TOKEN = %q, want from-file", got)
	}
}

func TestLoadEnvPrecedence(t *testing.T) {
	home := writeEnvHome(t, "OVERRIDDEN=from-file\nEMPTIED=\n")
	t.Setenv("OVERRIDDEN", "from-env")
	t.Setenv("EMPTIED", "from-env")
	t.Setenv("INHERITED_ONLY", "kept")
	if err := loadEnv(home); err != nil {
		t.Fatalf("loadEnv: %v", err)
	}
	if got := os.Getenv("OVERRIDDEN"); got != "from-file" {
		t.Errorf("OVERRIDDEN = %q, want from-file (file overrides inherited)", got)
	}
	if got, ok := os.LookupEnv("EMPTIED"); !ok || got != "" {
		t.Errorf("EMPTIED = %q (present=%v), want empty from file", got, ok)
	}
	if got := os.Getenv("INHERITED_ONLY"); got != "kept" {
		t.Errorf("INHERITED_ONLY = %q, want kept", got)
	}
}
