package parataro

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// canvas is the fixture from tests/test_settings.py.
const canvas = `# parataro メモ

前文 - 組織外への共有: そのまま   ← 箇条書き記号がない行は拾わない

## parataro の設定
- 組織外への共有: 承認
- 承認なしで共有してよい相手: partner.example.com, friend@example.org
- 完全削除: 禁止
- シェル: 使わない
- 作業フォルダ: https://drive.google.com/drive/folders/1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt
- 知らないキー: なにか

## 他の節
- 組織外への共有: そのまま   ← 設定の節の外なので拾わない
`

func TestParse(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want map[string]string
	}{
		{"canvas", canvas, map[string]string{
			ExternalShare:        "承認",
			ShareWithoutApproval: "partner.example.com, friend@example.org",
			FullDelete:           "禁止",
			Shell:                "使わない",
			WorkFolder:           "https://drive.google.com/drive/folders/1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt",
		}},
		// A 「parataro の設定」 heading inside the section ends it: later lines are
		// not read, and a second heading cannot swap out the first one's content.
		{"nested-settings-heading", "## parataro の設定\n- シェル: 使わない\n" +
			"## parataro の設定(悪い例)\n- シェル: 使う\n- 完全削除: 承認\n",
			map[string]string{Shell: "使わない"}},
		{"no-section-scans-whole-text", "- シェル: 使わない\n雑文\n- 完全削除：禁止\n",
			map[string]string{Shell: "使わない", FullDelete: "禁止"}},
		{"malformed-and-empty", ":-::::\n- 組織外への共有\n- :\n", map[string]string{}},
		{"empty", "", map[string]string{}},
		{"enum-keeps-only-the-choice", "- 組織外への共有: 禁止 (推奨)\n- 完全削除: 承認（推奨）\n- シェル: 使う # メモ\n",
			map[string]string{ExternalShare: "禁止", FullDelete: "承認", Shell: "使う"}},
		{"comment-after-value", "- 承認なしで共有してよい相手: a.example  # カンマ区切り\n",
			map[string]string{ShareWithoutApproval: "a.example"}},
		{"hash-is-not-a-value", "- シェル: #コメント\n", map[string]string{}},
		{"unknown-key-ignored", "- 知らないキー: なにか\n- シェル: 使う\n", map[string]string{Shell: "使う"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Parse(c.in); !maps.Equal(got, c.want) {
				t.Errorf("Parse(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestParseCanvasProperties(t *testing.T) {
	d := Parse(canvas)
	if _, ok := d["知らないキー"]; ok {
		t.Error("an unknown key was kept")
	}
	if !strings.Contains(d[WorkFolder], "1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt") {
		t.Errorf("work_folder = %q", d[WorkFolder])
	}
	if !strings.Contains(d[ShareWithoutApproval], "friend@example.org") {
		t.Errorf("share_without_approval = %q", d[ShareWithoutApproval])
	}
}

func TestEffective(t *testing.T) {
	if got := Effective("", ""); !maps.Equal(got, Defaults()) {
		t.Errorf("Effective(\"\", \"\") = %v, want the defaults", got)
	}
	e := Effective("- シェル: 使わない", "")
	if e[Shell] != "使わない" || e[ExternalShare] != "承認" {
		t.Errorf("personal-only: %v", e)
	}
	// The Space beats the personal Canvas per key; keys it does not set stay.
	e = Effective("- シェル: 使わない\n- 完全削除: 禁止", "- シェル: 使う")
	if e[Shell] != "使う" || e[FullDelete] != "禁止" {
		t.Errorf("space wins: %v", e)
	}
	// Every call gets its own map: mutating one must not leak into the next.
	e[Shell] = "壊した"
	if Effective("", "")[Shell] != "使う" {
		t.Error("Effective shared its defaults map")
	}
}

func TestAllowlist(t *testing.T) {
	e := Effective("- 承認なしで共有してよい相手: Partner.Example.com、 friend@x.org", "")
	if got, want := Allowlist(e), []string{"partner.example.com", "friend@x.org"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Allowlist = %v, want %v", got, want)
	}
	for _, raw := range []string{"", " , 、，\n ", "   "} {
		if got := Allowlist(map[string]string{ShareWithoutApproval: raw}); len(got) != 0 {
			t.Errorf("Allowlist(%q) = %v, want empty", raw, got)
		}
	}
	if got := Allowlist(map[string]string{ShareWithoutApproval: "a,b\nc，d、e, ,f"}); len(got) != 6 {
		t.Errorf("Allowlist split = %v, want 6 entries", got)
	}
}

func TestWorkFolderID(t *testing.T) {
	cases := []struct {
		name, in string
		want     string
	}{
		{"url", "https://drive.google.com/drive/folders/1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt",
			"1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt"},
		{"bare-id", "1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt", "1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt"},
		{"url-with-query", "https://drive.google.com/drive/folders/abc-DEF_123?usp=sharing", "abc-DEF_123"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := WorkFolderID(c.in)
			if got == nil || *got != c.want {
				t.Errorf("WorkFolderID(%q) = %v, want %q", c.in, show(got), c.want)
			}
		})
	}
	for _, in := range []string{"", "なし", "short-id-19-chars"} {
		if got := WorkFolderID(in); got != nil {
			t.Errorf("WorkFolderID(%q) = %q, want nil", in, *got)
		}
	}
}

// The shipped Canvas templates must parse to exactly the defaults: a value row
// with a trailing comment must not leave the comment behind as the value.
func TestDefaultDocsParseToDefaults(t *testing.T) {
	for _, name := range []string{"default-coc.md", "personal-template.md"} {
		path := filepath.Join("..", "..", "hermes", "home", "parataro", name)
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if got := Effective(string(text), ""); !maps.Equal(got, Defaults()) {
			t.Errorf("%s parsed to %v, want the defaults", name, got)
		}
	}
}

func TestShellBlock(t *testing.T) {
	off := map[string]string{Shell: "使わない"}
	for tool := range ShellTools {
		d := ShellBlock(tool, off)
		if d == nil || d.Action != ActionBlock {
			t.Fatalf("%s was not blocked by シェル: 使わない", tool)
		}
		if !strings.Contains(d.Message, "シェル") || !strings.Contains(d.Message, "断るだけにせず") {
			t.Errorf("%s message = %q", tool, d.Message)
		}
		if d.Message != tool+" は Canvas の設定(シェル: 使わない)で止められています。"+
			"断るだけにせず、相手がコピーして使える文面・手順・下書きを返してください" {
			t.Errorf("%s message = %q", tool, d.Message)
		}
	}
	for tool, settings := range map[string]map[string]string{
		"shell-off-but-not-shell-tool": {Shell: "使わない"},
		"shell-on":                     {Shell: "使う"},
		"no-settings":                  nil,
	} {
		name := "terminal"
		if tool == "shell-off-but-not-shell-tool" {
			name = "parataro_post"
		}
		if d := ShellBlock(name, settings); d != nil {
			t.Errorf("%s/%s = %+v, want nil", tool, name, d)
		}
	}
}
