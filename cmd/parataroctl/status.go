package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// report is the status JSON. Field order and names match bin/status.py's dict, and
// optional keys are only emitted when their source file exists (as in Python).
type report struct {
	JevKey  string `json:"jev_key"`
	Slack   any    `json:"slack"`
	Model   string `json:"model"`
	Gateway string `json:"gateway"`
	Stopped bool   `json:"stopped"`
	Meet    string `json:"meet"`
	// A typed nil interface value keeps the key and prints null, like Python's None.
	Patrols         any `json:"patrols,omitempty"`
	PatrolLastRun   any `json:"patrol_last_run,omitempty"`
	PatrolFailures  any `json:"patrol_failures,omitempty"`
	TokensThisMonth any `json:"tokens_this_month,omitempty"`
	BySpace         any `json:"by_space,omitempty"`
}

// readEnv parses HOME/.env the way cmd/monitor does: last match wins, matching quotes stripped.
func readEnv(home string) (map[string]string, error) {
	f, err := os.Open(filepath.Join(home, ".env"))
	if err != nil {
		return nil, errors.New("cannot read .env")
	}
	defer f.Close()
	env := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		key, value, found := strings.Cut(strings.TrimSpace(scanner.Text()), "=")
		key = strings.TrimSpace(key)
		if !found || key == "" || strings.HasPrefix(key, "#") {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		env[key] = value
	}
	if scanner.Err() != nil {
		return nil, errors.New("cannot read .env")
	}
	return env, nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// getJSON fetches url; the failure kind names the exception status.py would have reported.
func getJSON(client *http.Client, url, token string) (any, string) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, "URLError"
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "URLError"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, "HTTPError"
	}
	var out any
	if json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out) != nil {
		return nil, "JSONDecodeError"
	}
	return out, ""
}

// gatewayAlive reports whether gateway.pid names a live process; both the JSON and
// the legacy bare-number forms are accepted.
func gatewayAlive(home string) bool {
	raw, err := os.ReadFile(filepath.Join(home, "gateway.pid"))
	if err != nil {
		return false
	}
	text := strings.TrimSpace(string(raw))
	pid := 0
	if strings.HasPrefix(text, "{") {
		var id struct {
			PID int `json:"pid"`
		}
		if json.Unmarshal(raw, &id) != nil {
			return false
		}
		pid = id.PID
	} else if pid, err = strconv.Atoi(text); err != nil {
		return false
	}
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

// meetStatus runs `hermes meet status` only when a meeting is marked active.
func meetStatus(home, hermes string) string {
	if !isFile(filepath.Join(home, "workspace", "meetings", ".active.json")) {
		return "not running"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, hermes, "meet", "status")
	cmd.Env = append(os.Environ(), "HERMES_HOME="+home)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "error: TimeoutExpired"
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		if errors.Is(err, fs.ErrNotExist) {
			return "error: FileNotFoundError"
		}
		return "error: OSError"
	}
	var parsed any
	if json.Unmarshal(out, &parsed) != nil {
		return "error: JSONDecodeError"
	}
	status, ok := parsed.(map[string]any)
	if !ok {
		return "error: AttributeError"
	}
	if reason, _ := status["reason"].(string); reason != "no active meeting" {
		if err != nil {
			return "error: CalledProcessError"
		}
		if alive, _ := status["alive"].(bool); alive {
			return "active"
		}
	}
	return "not running"
}

// patrolChecks adds the patrol keys when cron/jobs.json exists.
func patrolChecks(home string, r *report) error {
	raw, err := os.ReadFile(filepath.Join(home, "cron", "jobs.json"))
	if err != nil {
		return nil
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return errors.New("cron/jobs.json: " + err.Error())
	}
	if fields, ok := parsed.(map[string]any); ok {
		parsed = fields["jobs"]
	}
	jobs, ok := parsed.([]any)
	if !ok {
		return errors.New("cron/jobs.json: jobs is not a list")
	}
	failures := []string{}
	count, last := 0, ""
	for _, item := range jobs {
		job, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := job["name"].(string)
		if !strings.HasPrefix(name, "parataro patrol") {
			continue
		}
		count++
		if at, ok := job["last_run_at"].(string); ok && at > last {
			last = at
		}
		if job["last_status"] == "error" {
			failures = append(failures, name)
		}
	}
	r.Patrols = count
	if last == "" {
		r.PatrolLastRun = (*string)(nil)
	} else {
		r.PatrolLastRun = last
	}
	r.PatrolFailures = failures
	return nil
}

// sqliteQuery runs a SELECT through the sqlite3 CLI and decodes its JSON rows.
// No -readonly: the plugin DB is WAL, and with the gateway down (no -shm) a read-only open fails.
func sqliteQuery(db, query string, rows any) error {
	cmd := exec.Command("sqlite3", "-json", db, query)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return errors.New("sqlite3: " + strings.TrimSpace(stderr.String()))
	}
	if strings.TrimSpace(stdout.String()) == "" {
		return nil // sqlite3 -json prints nothing for an empty result set
	}
	return json.Unmarshal([]byte(stdout.String()), rows)
}

// usageChecks adds the token counts when the usage database exists.
func usageChecks(home string, now time.Time, r *report) error {
	db := filepath.Join(home, "plugin-data", "parataro", "data.db")
	if _, err := os.Stat(db); err != nil {
		return nil
	}
	// month is always YYYY-MM, so inlining it cannot inject SQL.
	month := now.Format("2006-01")
	var totals []struct {
		Tokens int64 `json:"tokens"`
	}
	if err := sqliteQuery(db, "SELECT COALESCE(SUM(tokens_in+tokens_out),0) AS tokens FROM usage_month WHERE month='"+month+"'", &totals); err != nil {
		return err
	}
	var total int64
	if len(totals) > 0 {
		total = totals[0].Tokens
	}
	r.TokensThisMonth = total

	var spaces []struct {
		Space  string `json:"space"`
		Tokens *int64 `json:"tokens"`
	}
	if err := sqliteQuery(db, "SELECT space, SUM(tokens_in+tokens_out) AS tokens FROM usage_month WHERE month='"+month+"' GROUP BY space", &spaces); err != nil {
		return err
	}
	bySpace := map[string]*int64{}
	for _, row := range spaces {
		bySpace[row.Space] = row.Tokens
	}
	r.BySpace = bySpace
	return nil
}

func collect(home, hermes string, now time.Time) (report, map[string]string, error) {
	var r report
	env, err := readEnv(home)
	if err != nil {
		return r, nil, err
	}
	client := newClient()

	if strings.TrimSpace(env["PARATARO_JEV_API_KEY"]) != "" {
		r.JevKey = "configured (reachability not checked)"
	} else {
		r.JevKey = "missing (approval required)"
	}

	if token, ok := env["SLACK_BOT_TOKEN"]; !ok {
		r.Slack = "error: KeyError"
	} else {
		v, kind := getJSON(client, slackAPI+"/auth.test", token)
		fields, isObject := v.(map[string]any)
		switch {
		case kind != "":
			r.Slack = "error: " + kind
		case !isObject:
			r.Slack = "error: AttributeError"
		case fields["ok"] == true:
			r.Slack = "ok"
		default:
			if msg, ok := fields["error"].(string); ok {
				r.Slack = msg
			}
		}
	}

	if base, ok := env["PARATARO_MODEL_BASE_URL"]; !ok {
		r.Model = "error: KeyError"
	} else if _, kind := getJSON(client, strings.TrimRight(base, "/")+"/models", env["PARATARO_MODEL_API_KEY"]); kind != "" {
		r.Model = "error: " + kind
	} else {
		r.Model = "ok"
	}

	if gatewayAlive(home) {
		r.Gateway = "ok"
	} else {
		r.Gateway = "not running"
	}
	r.Stopped = exists(filepath.Join(home, "parataro.stopped"))
	r.Meet = meetStatus(home, hermes)

	if err := patrolChecks(home, &r); err != nil {
		return r, env, err
	}
	if err := usageChecks(home, now, &r); err != nil {
		return r, env, err
	}
	return r, env, nil
}

// exists follows symlinks, like Path.exists() in status.py.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func abnormal(r report) bool {
	slack, _ := r.Slack.(string)
	failures, _ := r.PatrolFailures.([]string)
	return slack != "ok" || r.Model != "ok" || r.Gateway != "ok" || len(failures) > 0
}

// notifyOps posts the failing checks to PARATARO_OPS_CHANNEL.
func notifyOps(env map[string]string, r report) error {
	// Without a token Slack rejects the call; status.py crashed here the same way, before posting.
	token, ok := env["SLACK_BOT_TOKEN"]
	if !ok {
		return errors.New("SLACK_BOT_TOKEN is not configured; no alert sent")
	}
	// shortcut: the alert text is Go's compact JSON, which lacks the space after ':' and
	// ',' that Python's json.dumps adds. Cosmetic; the stdout JSON is byte-compatible.
	checks, err := json.Marshal(r)
	if err != nil {
		return errors.New("cannot encode checks")
	}
	body, err := json.Marshal(map[string]string{
		"channel": env["PARATARO_OPS_CHANNEL"],
		"text":    "parataro の稼働確認で異常: " + string(checks),
	})
	if err != nil {
		return errors.New("cannot encode alert")
	}
	req, err := http.NewRequest(http.MethodPost, slackAPI+"/chat.postMessage", strings.NewReader(string(body)))
	if err != nil {
		return errors.New("cannot build Slack request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := newClient().Do(req)
	if err != nil {
		return errors.New("Slack alert failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("Slack alert returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func runStatus(home, hermes string, stdout io.Writer) int {
	r, env, err := collect(home, hermes, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "parataroctl status: "+err.Error())
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", " ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return 1
	}
	if !abnormal(r) {
		return 0
	}
	if env["PARATARO_OPS_CHANNEL"] != "" {
		if err := notifyOps(env, r); err != nil {
			fmt.Fprintln(os.Stderr, "parataroctl status: "+err.Error())
		}
	}
	return 1
}
