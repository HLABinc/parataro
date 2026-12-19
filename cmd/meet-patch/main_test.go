package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// upstreamTree is a fresh google-meet v0.4.0 install, unpatched.
func upstreamTree(t *testing.T) string {
	t.Helper()
	return writeTree(t, map[string]string{
		"__init__.py": upstreamInit, "meet_bot.py": upstreamBot, "tools.py": upstreamTools,
	})
}

func read(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

type snapshot struct {
	body    string
	modTime time.Time
}

func snapshots(t *testing.T, dir string) map[string]snapshot {
	t.Helper()
	snap := map[string]snapshot{}
	for _, name := range []string{"__init__.py", "meet_bot.py", "tools.py"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		snap[name] = snapshot{read(t, path), info.ModTime()}
	}
	return snap
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// TestAppliesEveryReplacement checks that every pinned swap happens and no
// upstream text survives it.
func TestAppliesEveryReplacement(t *testing.T) {
	dir := upstreamTree(t)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	for _, change := range changes(dir) {
		body := read(t, change.path)
		for _, rep := range change.reps {
			for _, gone := range rep.before {
				if strings.Contains(body, gone) {
					t.Errorf("%s: upstream text %q survives", change.path, firstLine(gone))
				}
			}
			if !strings.Contains(body, rep.after) {
				t.Errorf("%s: patched text %q missing", change.path, firstLine(rep.after))
			}
		}
	}
	init := read(t, filepath.Join(dir, "__init__.py"))
	if n := strings.Count(init, "def local_notes_only"); n != 1 {
		t.Errorf("__init__.py registers local_notes_only %d times, want 1", n)
	}
	if !strings.Contains(init, `if (get_hermes_home() / "parataro.stopped").exists():`) {
		t.Error("__init__.py does not respect parataro.stopped")
	}
	bot := read(t, filepath.Join(dir, "meet_bot.py"))
	for _, want := range []string{
		`("captionLanguage", "caption_language", "unknown")`,
		`("transcriptError", "transcript_error", None)`,
		"def record_caption(self, speaker: str, text: str, block_id: int | None = None)",
		"def _set_caption_language(page, language: str) -> None:",
	} {
		if !strings.Contains(bot, want) {
			t.Errorf("meet_bot.py misses %q", want)
		}
	}
}

// TestSecondRunChangesNothing covers re-running after the plugin is patched.
func TestSecondRunChangesNothing(t *testing.T) {
	dir := upstreamTree(t)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	before := snapshots(t, dir)
	time.Sleep(10 * time.Millisecond) // so an unnecessary rewrite would show in the mtime
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	after := snapshots(t, dir)
	for name, snap := range before {
		if after[name] != snap {
			t.Errorf("%s changed on the second run", name)
		}
	}
}

// TestMigratesPreviousPatch starts from the preceding installed patch, which
// used the older caption observer, in-place transcript writes and join buttons.
func TestMigratesPreviousPatch(t *testing.T) {
	dir := upstreamTree(t)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	botPath := filepath.Join(dir, "meet_bot.py")
	patched := read(t, botPath)
	previous := patched
	for _, swap := range [][2]string{
		{rowCaptions, rowCaptionsV1},
		{recordBlock, recordInPlace},
		{flushAndLeave, flushAndLeaveV1},
		{transcriptStatus, languageStatus},
		{transcriptImports, botImports},
		{joinHereToo, joinButtons},
		{reportJoinError, runJoin},
	} {
		if strings.Count(previous, swap[0]) != 1 {
			t.Fatalf("patched file has %d of %q, want 1", strings.Count(previous, swap[0]), firstLine(swap[0]))
		}
		previous = strings.Replace(previous, swap[0], swap[1], 1)
	}
	write(t, botPath, previous)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	if got := read(t, botPath); got != patched {
		t.Error("migrating the previous patch did not reproduce the patched file")
	}
	snapshot := snapshots(t, dir)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	if after := snapshots(t, dir); after["meet_bot.py"] != snapshot["meet_bot.py"] {
		t.Error("meet_bot.py changed on the third run")
	}
}

// TestRefusesTamperedSource leaves every file alone when the source differs.
func TestRefusesTamperedSource(t *testing.T) {
	dir := upstreamTree(t)
	write(t, filepath.Join(dir, "meet_bot.py"), "# changed upstream\n")
	err := run(dir)
	if err == nil {
		t.Fatal("tampered source was patched")
	}
	if want := filepath.Join(dir, "meet_bot.py") + ": unexpected google-meet v0.4.0 source; review the patch"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if got := read(t, filepath.Join(dir, "__init__.py")); got != upstreamInit {
		t.Error("__init__.py was replaced even though another file failed")
	}
	if got := read(t, filepath.Join(dir, "meet_bot.py")); got != "# changed upstream\n" {
		t.Error("tampered meet_bot.py was rewritten")
	}
}

// TestOnlyChangedFilesRewritten keeps an already patched file untouched.
func TestOnlyChangedFilesRewritten(t *testing.T) {
	patched := upstreamTree(t)
	if err := run(patched); err != nil {
		t.Fatal(err)
	}
	init := read(t, filepath.Join(patched, "__init__.py"))
	dir := writeTree(t, map[string]string{
		"__init__.py": init, "meet_bot.py": upstreamBot, "tools.py": upstreamTools,
	})
	before := snapshots(t, dir)
	if err := run(dir); err != nil {
		t.Fatal(err)
	}
	after := snapshots(t, dir)
	if after["__init__.py"] != before["__init__.py"] {
		t.Error("already patched __init__.py was rewritten")
	}
	if after["meet_bot.py"] == before["meet_bot.py"] {
		t.Error("meet_bot.py was not patched")
	}
}

func TestCLI(t *testing.T) {
	t.Run("usage", func(t *testing.T) {
		var stderr strings.Builder
		if code := cli(nil, &stderr); code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "usage: meet-patch PLUGIN_DIR") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
	t.Run("patches", func(t *testing.T) {
		var stderr strings.Builder
		if code := cli([]string{upstreamTree(t)}, &stderr); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		if stderr.Len() != 0 {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
	t.Run("unknown source", func(t *testing.T) {
		dir := upstreamTree(t)
		write(t, filepath.Join(dir, "tools.py"), "# changed upstream\n")
		var stderr strings.Builder
		if code := cli([]string{dir}, &stderr); code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
		want := filepath.Join(dir, "tools.py") + ": unexpected google-meet v0.4.0 source; review the patch\n"
		if stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
	})
	t.Run("missing dir", func(t *testing.T) {
		var stderr strings.Builder
		if code := cli([]string{filepath.Join(t.TempDir(), "absent")}, &stderr); code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
		if stderr.Len() == 0 {
			t.Error("missing plugin dir was silent")
		}
	})
}

// TestCaptionObserver checks the patched browser script itself: Meet revises
// and replaces caption nodes, and only settled blocks become transcript lines.
func TestCaptionObserver(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js needed to exercise the caption observer")
	}
	script := `
const assert = require('node:assert/strict');
let now = 0;
let root;
const box = (speaker, ...childNodes) => ({
  childNodes,
  closest: () => ({querySelector: () => speaker ? {textContent: speaker} : null}),
  matches: () => true,
});
const region = (...boxes) => ({querySelectorAll: () => boxes});
const window = {};
const document = {querySelector: () => root};
const performance = {now: () => now};
const setInterval = () => {};
class MutationObserver { observe() {} disconnect() {} }
const a = {textContent: '今日は哀'};
const b = {textContent: '田中'};
const c = {textContent: 'はい'};
const alice = box('Alice', a);
root = region(alice);
(() => {
` + rowCaptions + `
})();
const drain = (t, final = false) => {
  now = t;
  return window.__hermesMeetDrain({final}).map(({id, speaker, text}) => [id, speaker, text]);
};
assert.deepEqual(drain(0), []);
alice.childNodes.push(b);
assert.deepEqual(drain(500), []);
alice.childNodes.pop();
a.textContent = '来週の会場は田中';
assert.deepEqual(drain(1000), []);
assert.deepEqual(drain(4000), [[1, 'Alice', '来週の会場は田中']]);
alice.childNodes.push(b); // Meet reuses even the text node of a temporary split.
a.textContent = '来週の会場は';
assert.deepEqual(drain(4200), []);
assert.deepEqual(drain(7200), [[1, 'Alice', '来週の会場は']]);
const bob = box('Bob', c);
root = region(alice, bob);
assert.deepEqual(drain(7300), [[2, 'Alice', '田中']]);
c.textContent = 'はい、確認します';
assert.deepEqual(drain(7400, true), [[3, 'Bob', 'はい、確認します']]);
assert.deepEqual(drain(7500, true), []);
bob.childNodes[0] = {textContent: 'では次へ'};
assert.deepEqual(drain(7600), []);
bob.childNodes[0] = {textContent: '続けます'};
assert.deepEqual(drain(7700, true), [[4, 'Bob', 'では次へ'], [5, 'Bob', '続けます']]);
const legacy = box('Carol', {textContent: '終わり'});
legacy.matches = () => false;
Object.defineProperty(legacy, 'textContent', {get: () => legacy.childNodes[0].textContent});
root = region(legacy);
assert.deepEqual(drain(7800, true), [[6, 'Carol', '終わり']]);
legacy.childNodes[0] = {textContent: 'ありがとう'};
assert.deepEqual(drain(7900, true), [[7, 'Carol', 'ありがとう']]);
`
	cmd := exec.Command(node, "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("caption observer: %v\n%s", err, out)
	}
}
