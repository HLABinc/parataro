// meet-patch applies the offline, exact-source patches to the pinned Hermes google-meet plugin.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// replacement is one text swap: any one of before must occur exactly once, and
// after must not be present yet (otherwise the file is reported as unknown).
type replacement struct {
	before []string
	after  string
}

type fileChange struct {
	path string
	reps []replacement
}

func main() {
	os.Exit(cli(os.Args[1:], os.Stderr))
}

func cli(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: meet-patch PLUGIN_DIR")
		return 1
	}
	if err := run(args[0]); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// run validates every file first, then replaces only the files it changed.
func run(plugin string) error {
	type validated struct {
		path            string
		source, patched string
	}
	var all []validated
	for _, change := range changes(plugin) {
		source, patched, err := patch(change)
		if err != nil {
			return err
		}
		all = append(all, validated{change.path, source, patched})
	}
	for _, file := range all {
		if file.source == file.patched {
			continue
		}
		if err := replace(file.path, file.patched); err != nil {
			return err
		}
	}
	return nil
}

func patch(change fileChange) (source, patched string, err error) {
	data, err := os.ReadFile(change.path)
	if err != nil {
		return "", "", err
	}
	source = normalizeNewlines(string(data))
	patched = source
	for _, rep := range change.reps {
		var matches []string
		for _, variant := range rep.before {
			for n := strings.Count(patched, variant); n > 0; n-- {
				matches = append(matches, variant)
			}
		}
		if strings.Count(patched, rep.after) == 1 && len(matches) == 0 {
			continue // already patched
		}
		if len(matches) != 1 || strings.Contains(patched, rep.after) {
			return "", "", fmt.Errorf("%s: unexpected google-meet v0.4.0 source; review the patch", change.path)
		}
		patched = strings.ReplaceAll(patched, matches[0], rep.after)
	}
	return source, patched, nil
}

// normalizeNewlines matches reading the file in text mode: CRLF and CR become LF.
func normalizeNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func replace(path, text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.WriteString(text)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

func changes(plugin string) []fileChange {
	return []fileChange{
		{filepath.Join(plugin, "__init__.py"), []replacement{
			{[]string{register}, allowExternal},
			{[]string{toolsRegistration}, notesOnly},
		}},
		{filepath.Join(plugin, "meet_bot.py"), []replacement{
			{[]string{botImports}, transcriptImports},
			{[]string{captionStatus, languageStatus}, transcriptStatus},
			{[]string{observerObserve, observerReattach, rowCaptionsV1}, rowCaptions},
			{[]string{record, recordInPlace}, recordBlock},
			{[]string{enableCaptions}, selectLanguage},
			{[]string{loopStart}, languageConfig},
			{[]string{loopCaptions}, languageAttempts},
			{[]string{drainLoop}, drainBlocks},
			{[]string{leaveCall, flushAndLeaveV1}, flushAndLeave},
			{[]string{join}, guestJoin},
			{[]string{joinButtons}, joinHereToo},
			{[]string{runJoin}, reportJoinError},
			{[]string{contextArgs}, currentUserAgent},
		}},
		{filepath.Join(plugin, "tools.py"), []replacement{
			{[]string{localJoin}, signedInJoin},
		}},
	}
}
