// Package parataro is a Go port of the pure-logic modules of the Hermes plugin
// hermes/plugins/parataro: Canvas settings, run context and the Jev approval
// judgment. Nothing here is wired into the live plugin yet; the Python plugin
// stays authoritative (phase 0 of the migration).
//
// Everything that needs Hermes internals is left to the caller instead of being
// reached for here: no Hermes globals, ContextVars or store are read. The pieces
// that touch the outside world are plain arguments or small injectable fields —
// settings arrive as map[string]string from the caller (ST.effective in Python),
// the environment, HTTP client, logger and nonce source are fields on Client and
// Gate, and the decisions come back as *Decision values the caller turns into
// Hermes hook results. Absent optional values (Python None) are nil pointers;
// an empty input string means None.
package parataro

import (
	"regexp"
	"strings"
)

// Settings keys, as they appear in facts["settings"].
const (
	ExternalShare        = "external_share"          // 承認 / そのまま / 禁止
	ShareWithoutApproval = "share_without_approval"  // comma separated emails/domains
	FullDelete           = "full_delete"             // 承認 / 禁止
	Shell                = "shell"                   // 使う / 使わない
	WorkFolder           = "work_folder"             // Drive folder URL or ID
)

// pythonSpace is Python's unicode \s for str, which Go's ASCII \s is not.
const pythonSpace = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	headingRE    = regexp.MustCompile(`^#{1,6}[` + pythonSpace + `]+`)
	lineRE       = regexp.MustCompile(`^[` + pythonSpace + `>*-]*[` + pythonSpace + `]*([^:：` + pythonSpace + `][^:：]*?)[` + pythonSpace + `]*[:：][` + pythonSpace + `]*(.*?)[` + pythonSpace + `]*$`)
	listSplitRE  = regexp.MustCompile(`[,、，\n]`)
	driveIDRE    = regexp.MustCompile(`/folders/([\p{L}\p{N}_-]+)|[\p{L}\p{N}_-]{20,}`)
	commentRE    = regexp.MustCompile(`[` + pythonSpace + `]+#`)
	enumSplitRE  = regexp.MustCompile(`[` + pythonSpace + `(（]`)
	splitLinesRE = regexp.MustCompile(`\r\n|[\r\n\v\f\x1c-\x1e\x85\x{2028}\x{2029}]`)
)

// settingsKeys maps a Canvas label to the facts key and its default.
var settingsKeys = []struct{ key, label, def string }{
	{ExternalShare, "組織外への共有", "承認"},
	{ShareWithoutApproval, "承認なしで共有してよい相手", ""},
	{FullDelete, "完全削除", "承認"},
	{Shell, "シェル", "使う"},
	{WorkFolder, "作業フォルダ", ""},
}

var (
	labelToKey = func() map[string]string {
		m := make(map[string]string, len(settingsKeys))
		for _, k := range settingsKeys {
			m[k.label] = k.key
		}
		return m
	}()
	// Enum keys drop trailing commentary such as 「禁止 (推奨)」.
	enumKeys = map[string]bool{ExternalShare: true, FullDelete: true, Shell: true}
)

// Defaults returns the settings a Canvas that says nothing produces.
func Defaults() map[string]string {
	m := make(map[string]string, len(settingsKeys))
	for _, k := range settingsKeys {
		m[k.key] = k.def
	}
	return m
}

// splitLines is Python's str.splitlines.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := splitLinesRE.Split(text, -1)
	if last := len(lines) - 1; lines[last] == "" {
		lines = lines[:last]
	}
	return lines
}

// settingsLines returns the 「parataro…設定」 section, or every line when there
// is no such heading. The section ends at the next heading of any level.
func settingsLines(text string) []string {
	lines := splitLines(text)
	start := -1
	for i, line := range lines {
		if !headingRE.MatchString(line) {
			continue
		}
		if start >= 0 {
			return lines[start:i]
		}
		if strings.Contains(line, "parataro") && strings.Contains(line, "設定") {
			start = i + 1
		}
	}
	if start >= 0 {
		return lines[start:]
	}
	return lines
}

// Parse reads the settings out of a Canvas body. Only keys that were found are
// in the result; defaults are not filled in. Unknown keys, unknown values and
// broken lines silently fall back to the default.
func Parse(canvasText string) map[string]string {
	out := map[string]string{}
	for _, line := range settingsLines(canvasText) {
		m := lineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key, known := labelToKey[strings.TrimSpace(m[1])]
		value := strings.TrimSpace(m[2])
		if idx := commentRE.FindStringIndex(value); idx != nil {
			value = strings.TrimSpace(value[:idx[0]])
		}
		if !known || value == "" || strings.HasPrefix(value, "#") {
			continue
		}
		if enumKeys[key] {
			if idx := enumSplitRE.FindStringIndex(value); idx != nil {
				value = value[:idx[0]]
			}
		}
		out[key] = value
	}
	return out
}

// Effective merges the personal and the Space Canvas; the Space wins per key.
func Effective(personalText, spaceText string) map[string]string {
	merged := Defaults()
	for _, text := range []string{personalText, spaceText} {
		for k, v := range Parse(text) {
			merged[k] = v
		}
	}
	return merged
}

// Allowlist returns the people who may be shared with without approval
// (lowercased, in written order).
func Allowlist(settings map[string]string) []string {
	out := []string{}
	for _, x := range listSplitRE.Split(settings[ShareWithoutApproval], -1) {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, strings.ToLower(x))
		}
	}
	return out
}

// WorkFolderID picks the folder ID out of the 作業フォルダ value (URL or ID), or
// nil when there is none.
func WorkFolderID(value string) *string {
	if value == "" {
		return nil
	}
	m := driveIDRE.FindStringSubmatch(value)
	if m == nil {
		return nil
	}
	if m[1] != "" {
		return &m[1]
	}
	return &m[0]
}

// ShellTools are the tools 「シェル: 使わない」 stops: anything that reaches
// files or execution through the container.
var ShellTools = map[string]bool{
	"terminal": true, "process_manage": true, "execute_code": true,
	"read_file": true, "write_file": true, "patch": true, "search_files": true,
}

// ShellBlock returns the decision that stops a shell tool when the Canvas says
// シェル: 使わない, or nil to leave the call alone.
func ShellBlock(toolName string, settings map[string]string) *Decision {
	if !ShellTools[toolName] || settings[Shell] != "使わない" {
		return nil
	}
	return &Decision{Action: ActionBlock, Message: toolName +
		" は Canvas の設定(シェル: 使わない)で止められています。" +
		"断るだけにせず、相手がコピーして使える文面・手順・下書きを返してください"}
}
