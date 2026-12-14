package parataro

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type filesParity struct {
	Attachments []struct {
		Name string
		URLs []any
		Out  []string
	}
	Fetch []struct {
		Name, Data string
		InfoError  string `json:"info_error"`
		Length     *int
		Info, Out  map[string]any
		Allowed    []string
		Requests   []string
		Writes     []string
	}
	Cleanup struct {
		Paths, Unlinked []string
		Count           int
	}
	Sweep struct {
		Unlinked []string
		Out      FilesSweepResult
	}
	Agents []struct{ Name, Backend, Path, Out, Base string }
}

var filesFixtureNonce = regexp.MustCompile(`(img_|doc_)[0-9a-f]{12}`)

func TestFilesFetchParity(t *testing.T) {
	var fixture filesParity
	slackFixture(t, "files_parity.json", &fixture)
	for _, c := range fixture.Fetch {
		t.Run(c.Name, func(t *testing.T) {
			home := t.TempDir()
			var requests []string
			var infoCalls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/files.info" {
					infoCalls.Add(1)
					if err := r.ParseForm(); err != nil || r.PostForm.Get("file") != "F1" {
						t.Errorf("files.info form: %v, %v", r.PostForm, err)
					}
					payload := map[string]any{"ok": true, "file": c.Info}
					if c.InfoError != "" {
						payload = map[string]any{"ok": false, "error": c.InfoError}
					}
					if err := json.NewEncoder(w).Encode(payload); err != nil {
						t.Error(err)
					}
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				if c.Length != nil {
					_, _ = io.WriteString(w, strings.Repeat("x", *c.Length))
				} else {
					_, _ = io.WriteString(w, c.Data)
				}
			}, func(r *http.Request) {
				if r.URL.Scheme == "https" {
					requests = append(requests, r.URL.String())
				}
			})
			f := Files{Home: home, Slack: client}
			got, err := f.Fetch(context.Background(), "F1", c.Allowed)
			if err != nil {
				t.Fatal(err)
			}
			if infoCalls.Load() != 1 || !slices.Equal(requests, c.Requests) {
				t.Errorf("requests = %v (files.info: %d), want %v (files.info: 1)", requests, infoCalls.Load(), c.Requests)
			}
			if p, ok := got["path"].(string); ok {
				data, err := os.ReadFile(p)
				if err != nil || string(data) != c.Data {
					t.Fatalf("cached data = %q, err = %v", data, err)
				}
				got["path"] = filesFixtureNonce.ReplaceAllString(strings.Replace(p, home, "$HOME", 1), "${1}0123456789ab")
				got["sandbox_path"] = filesFixtureNonce.ReplaceAllString(got["sandbox_path"].(string), "${1}0123456789ab")
				if len(c.Writes) != 1 || c.Writes[0] != got["path"] {
					t.Errorf("write = %q, want %v", got["path"], c.Writes)
				}
			} else if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
				t.Errorf("rejected fetch created cache entries: %v %v", entries, err)
			}
			sameJSON(t, got, c.Out)
		})
	}
}

func filesFixtureWrite(t *testing.T, p string, mtime int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(mtime, 0)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func filesFixtureLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func filesFixtureLayout(t *testing.T) (Files, func(string) string, []string) {
	t.Helper()
	tmp := t.TempDir()
	f := Files{Home: filepath.Join(tmp, "home"), Warnf: func(string, ...any) {}}
	expand := strings.NewReplacer("$HOME", f.Home, "$TEMP", tmp).Replace
	paths := []string{"$HOME/cache/documents/doc_1_a.pdf", "$HOME/attachments/images/i.png", "$HOME/SOUL.md",
		"$HOME/cache/images/img_old.jpg", "$HOME/cache/images/img_new.jpg", "$HOME/cache/images/img_cutoff.jpg",
		"$HOME/cache/spillover/s.txt", "$HOME/cache/images/sub/nested.jpg", "$HOME/cache/audio/not-old", "$TEMP/never_touch"}
	for _, p := range paths {
		mtime := map[string]int64{"img_new.jpg": 4000, "img_cutoff.jpg": 1400, "not-old": 5000}[filepath.Base(p)]
		filesFixtureWrite(t, expand(p), mtime)
	}
	links := [][2]string{
		{"$HOME/SOUL.md", "$HOME/cache/images/outside-link"},
		{"$HOME/cache/images/img_old.jpg", "$HOME/cache/images/inside-link"},
		{"$HOME/cache/images/img_old.jpg", "$HOME/outside-link-in"},
		{"$TEMP", "$HOME/cache/documents/outside-dir"},
	}
	for _, l := range links {
		filesFixtureLink(t, expand(l[0]), expand(l[1]))
		paths = append(paths, l[1])
	}
	return f, expand, paths
}

func filesFixtureRemoved(t *testing.T, expand func(string) string, paths, want []string) {
	t.Helper()
	got := []string{}
	for _, p := range paths {
		if _, err := os.Lstat(expand(p)); errors.Is(err, os.ErrNotExist) {
			got = append(got, p)
		} else if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(got)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("removed = %v, want %v", got, want)
	}
}

func TestFilesRulesParity(t *testing.T) {
	var fixture filesParity
	slackFixture(t, "files_parity.json", &fixture)
	for _, c := range fixture.Attachments {
		t.Run("attachments/"+c.Name, func(t *testing.T) {
			sameJSON(t, AttachmentPaths(c.URLs), c.Out)
		})
	}
	t.Run("cleanup", func(t *testing.T) {
		f, expand, paths := filesFixtureLayout(t)
		c := fixture.Cleanup
		in := make([]string, len(c.Paths))
		for i, p := range c.Paths {
			in[i] = expand(p)
		}
		if n := f.Cleanup(in); n != c.Count {
			t.Errorf("cleanup count = %d, want %d", n, c.Count)
		}
		filesFixtureRemoved(t, expand, paths, c.Unlinked)
	})
	t.Run("sweep", func(t *testing.T) {
		f, expand, paths := filesFixtureLayout(t)
		got, err := f.Sweep(time.Unix(5000, 0), FilesSweepMaxAge)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got, fixture.Sweep.Out)
		filesFixtureRemoved(t, expand, paths, fixture.Sweep.Unlinked)
	})
	for _, c := range fixture.Agents {
		t.Run("sandbox/"+c.Name, func(t *testing.T) {
			f, expand, _ := filesFixtureLayout(t)
			f.Backend, f.SandboxBase = c.Backend, c.Base
			filesFixtureWrite(t, expand("$HOME/document_cache/note.txt"), 0)
			f.ResolveDir = func(newSubpath, oldName string) string {
				if oldName == "document_cache" {
					return expand("$HOME/document_cache")
				}
				return filepath.Join(f.Home, newSubpath)
			}
			if got, want := f.AgentPath(expand(c.Path)), expand(c.Out); got != want {
				t.Errorf("sandbox path = %q, want %q", got, want)
			}
		})
	}
}

func TestFilesCleanupBoundaries(t *testing.T) {
	f, expand, _ := filesFixtureLayout(t)
	legacy := expand("$HOME/document_cache")
	f.ResolveDir = func(_, oldName string) string {
		if oldName == "document_cache" {
			return legacy
		}
		return ""
	}
	legacyFile := filepath.Join(legacy, "note.txt")
	filesFixtureWrite(t, legacyFile, 0)
	empty := expand("$HOME/cache/images/empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	missingParent := expand("$HOME/cache/images/not-there/../img_old.jpg")
	if got := f.Cleanup([]string{legacyFile, empty, expand("$HOME/outside-link-in"), missingParent}); got != 1 {
		t.Fatalf("cleanup count = %d, want 1", got)
	}
	if _, err := os.Stat(empty); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(expand("$HOME/cache/images/img_old.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(expand("$HOME/outside-link-in")); err != nil {
		t.Fatal(err)
	}
	if got := f.Cleanup([]string{expand("$HOME/cache/images/none")}); got != 0 {
		t.Errorf("cleanup missing = %d, want 0", got)
	}
}

func TestFilesAllowedChannels(t *testing.T) {
	for _, c := range []struct {
		name string
		run  RunContext
		dm   string
		want []string
	}{
		{"Space", RunContext{Kind: PublicChannel, Space: str("C1"), SpaceCanvasOf: str("C1")}, "D1", []string{"C1"}},
		{"plain DM", RunContext{Kind: DM, Requester: str("U1"), ChatID: str("DX")}, "D1", []string{"D1"}},
		{"no requester", RunContext{Kind: DM}, "D1", []string{}},
		{"split view member", RunContext{Kind: SplitView, Viewing: str("C1"), SpaceCanvasOf: str("C1")}, "D1", []string{"C1"}},
		{"split view nonmember", RunContext{Kind: SplitView, Viewing: str("C1")}, "D1", []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sameJSON(t, FileAllowedChannels(c.run, c.dm), c.want)
		})
	}
}
