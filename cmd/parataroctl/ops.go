package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// hermesBin mirrors bin/parataro: HERMES_BIN overrides the hermes executable.
func hermesBin() string {
	if bin := os.Getenv("HERMES_BIN"); bin != "" {
		return bin
	}
	return "hermes"
}

type slackUser struct {
	ID           string `json:"id"`
	Deleted      bool   `json:"deleted"`
	IsBot        bool   `json:"is_bot"`
	IsRestricted bool   `json:"is_restricted"`
}

// listUsers returns the workspace member IDs allowed to talk to the bot, following cursor pagination.
func listUsers(client *http.Client, token string) ([]string, error) {
	var ids []string
	cursor := ""
	for {
		query := url.Values{"limit": {"200"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		req, err := http.NewRequest(http.MethodGet, slackAPI+"/users.list?"+query.Encode(), nil)
		if err != nil {
			return nil, errors.New("users.list: cannot build request")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("users.list: request failed")
		}
		var page struct {
			OK       bool        `json:"ok"`
			Error    string      `json:"error"`
			Members  []slackUser `json:"members"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, errors.New("users.list: invalid response")
		}
		if !page.OK {
			return nil, fmt.Errorf("users.list: %s", page.Error)
		}
		for _, u := range page.Members {
			if !u.Deleted && !u.IsBot && !u.IsRestricted && u.ID != "USLACKBOT" {
				ids = append(ids, u.ID)
			}
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			return ids, nil
		}
	}
}

// setEnvValue rewrites path without its KEY lines plus one new KEY=value line,
// atomically (temp file + rename) and mode 0600, keeping every other line.
func setEnvValue(path, key, value string) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return errors.New("cannot read .env")
	}
	var buf strings.Builder
	content := strings.TrimSuffix(string(old), "\n")
	if content != "" {
		for _, line := range strings.Split(content, "\n") {
			if strings.HasPrefix(line, key+"=") {
				continue
			}
			buf.WriteString(line)
			buf.WriteString("\n")
		}
	}
	buf.WriteString(key + "=" + value + "\n")

	tmp, err := os.CreateTemp(filepath.Dir(path), ".env.tmp*")
	if err != nil {
		return errors.New("cannot write .env")
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once the rename succeeds
	if _, err := tmp.WriteString(buf.String()); err != nil {
		tmp.Close()
		return errors.New("cannot write .env")
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return errors.New("cannot write .env")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("cannot write .env")
	}
	if err := os.Rename(name, path); err != nil {
		return errors.New("cannot replace .env")
	}
	return nil
}

// allowlist rebuilds SLACK_ALLOWED_USERS in HOME/.env from the workspace member list.
func allowlist(home string, stdout io.Writer) error {
	env, err := readEnv(home)
	if err != nil {
		return err
	}
	ids, err := listUsers(newClient(), env["SLACK_BOT_TOKEN"])
	if err != nil {
		return err
	}
	if err := setEnvValue(filepath.Join(home, ".env"), "SLACK_ALLOWED_USERS", strings.Join(ids, ",")); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "allowlist: %d users\n", len(ids))
	return nil
}

// stop marks parataro as stopped and leaves an active Meet call.
func stop(home string, stdout io.Writer) error {
	if err := os.WriteFile(filepath.Join(home, "parataro.stopped"), nil, 0600); err != nil {
		return errors.New("cannot create parataro.stopped")
	}
	if isFile(filepath.Join(home, "workspace", "meetings", ".active.json")) {
		cmd := exec.Command(hermesBin(), "meet", "stop")
		cmd.Env = append(os.Environ(), "HERMES_HOME="+home)
		cmd.Stdout, cmd.Stderr = stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return errors.New("hermes meet stop failed")
		}
	}
	fmt.Fprintln(stdout, "stopped (投稿・起床を止めました)")
	return nil
}

func resume(home string, stdout io.Writer) error {
	if err := os.Remove(filepath.Join(home, "parataro.stopped")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot remove parataro.stopped")
	}
	fmt.Fprintln(stdout, "resumed")
	return nil
}

// meetPinned reports the fixed google-meet install that bin/parataro setup_meet requires.
func meetPinned(plugins, sha string) bool {
	raw, err := os.ReadFile(filepath.Join(plugins, ".install-metadata.json"))
	if err != nil {
		return false
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(raw, &metadata) != nil {
		return false
	}
	record, ok := metadata["google-meet"]
	if !ok {
		return false
	}
	var fields struct {
		Revision string `json:"revision"`
		Pinned   bool   `json:"pinned"`
	}
	if json.Unmarshal(record, &fields) != nil || fields.Revision != sha || !fields.Pinned {
		return false
	}
	return isFile(filepath.Join(plugins, "google-meet", "plugin.yaml"))
}
