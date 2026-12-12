// monitor checks the Hermes gateway without sharing its PID namespace.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	checkInterval = time.Minute
	heartbeatTTL  = 2 * checkInterval
	reminderEvery = 6 * time.Hour
	slackURL      = "https://slack.com/api/chat.postMessage"
)

type status struct {
	Healthy   bool       `json:"healthy"`
	Stopped   bool       `json:"stopped"`
	Gateway   string     `json:"gateway"`
	Slack     string     `json:"slack"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type identity struct {
	PID       int   `json:"pid"`
	StartTime int64 `json:"start_time"`
}

func readPID(home string) (id identity, ok bool) {
	raw, err := os.ReadFile(filepath.Join(home, "gateway.pid"))
	if err != nil {
		return id, false
	}
	if json.Unmarshal(raw, &id) != nil && json.Unmarshal(raw, &id.PID) != nil {
		return id, false
	}
	return id, id.PID > 0
}

func inspect(home string, now time.Time) status {
	s := status{Gateway: "state unavailable", Slack: "unknown"}
	if home == "" {
		s.Gateway = "HERMES_HOME is not set"
		return s
	}
	_, markerErr := os.Lstat(filepath.Join(home, "parataro.stopped"))
	s.Stopped = markerErr == nil
	var state struct {
		identity
		Gateway   string     `json:"gateway_state"`
		UpdatedAt *time.Time `json:"updated_at"`
		Platforms map[string]struct {
			State string `json:"state"`
		} `json:"platforms"`
	}
	raw, err := os.ReadFile(filepath.Join(home, "gateway_state.json"))
	if err != nil || json.Unmarshal(raw, &state) != nil {
		return s
	}
	s.UpdatedAt = state.UpdatedAt
	s.Slack = "not connected"
	if state.Platforms["slack"].State == "connected" {
		s.Slack = "connected"
	}
	pid, ok := readPID(home)
	switch {
	case !ok:
		s.Gateway = "pid unavailable"
	case pid.PID != state.PID || (pid.StartTime != 0 && state.StartTime != 0 && pid.StartTime != state.StartTime):
		s.Gateway = "pid mismatch"
	case s.UpdatedAt == nil || now.Sub(*s.UpdatedAt) > heartbeatTTL || s.UpdatedAt.After(now.Add(checkInterval)):
		s.Gateway = "heartbeat stale or invalid"
	case state.Gateway != "running":
		s.Gateway = "not running"
	default:
		s.Gateway = "ok"
	}
	s.Healthy = s.Gateway == "ok" && s.Slack == "connected"
	return s
}

func slackBotToken(home string) (string, error) {
	f, err := os.Open(filepath.Join(home, ".env"))
	if err != nil {
		return "", errors.New("cannot read .env")
	}
	defer f.Close()
	var token string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		key, value, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(key) != "SLACK_BOT_TOKEN" {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		token = value
	}
	if scanner.Err() != nil {
		return "", errors.New("cannot read .env")
	}
	if token == "" {
		return "", errors.New("SLACK_BOT_TOKEN is not configured")
	}
	return token, nil
}

type watchdog struct {
	home, channel, endpoint string
	client                  *http.Client
	// shortcut: restarts forget alerts, persist only if restart deduplication is needed.
	lastDown time.Time
}

func (w *watchdog) check(ctx context.Context, now time.Time) error {
	s := inspect(w.home, now)
	if s.Stopped || w.channel == "" {
		return nil
	}
	var message string
	switch {
	case s.Healthy && !w.lastDown.IsZero():
		message = "parataro の稼働が復旧しました。"
	case !s.Healthy && w.lastDown.IsZero():
		message = fmt.Sprintf("parataro の稼働確認で異常: gateway=%s, Slack=%s", s.Gateway, s.Slack)
	case !s.Healthy && now.Sub(w.lastDown) >= reminderEvery:
		message = fmt.Sprintf("parataro の異常が継続中: gateway=%s, Slack=%s", s.Gateway, s.Slack)
	default:
		return nil
	}
	if err := w.post(ctx, message); err != nil {
		return err
	}
	if s.Healthy {
		w.lastDown = time.Time{}
	} else {
		w.lastDown = now
	}
	return nil
}

func (w *watchdog) post(ctx context.Context, message string) error {
	token, err := slackBotToken(w.home)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"channel": w.channel, "text": message})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("cannot construct Slack request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := w.client.Do(req)
	if err != nil {
		return errors.New("Slack request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Slack returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil || !result.OK {
		return errors.New("Slack did not accept the message")
	}
	return nil
}

func once(out io.Writer, home string, now time.Time) int {
	s := inspect(home, now)
	if json.NewEncoder(out).Encode(s) != nil || !s.Healthy {
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) > 2 || (len(os.Args) == 2 && os.Args[1] != "once") {
		fmt.Fprintln(os.Stderr, "usage: monitor [once]")
		os.Exit(1)
	}
	home := os.Getenv("HERMES_HOME")
	if len(os.Args) == 2 {
		os.Exit(once(os.Stdout, home, time.Now()))
	}
	if home == "" {
		fmt.Fprintln(os.Stderr, "HERMES_HOME is required")
		os.Exit(1)
	}

	w := &watchdog{
		home: home, channel: strings.TrimSpace(os.Getenv("PARATARO_OPS_CHANNEL")), endpoint: slackURL,
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if w.channel == "" {
		log.Print("PARATARO_OPS_CHANNEL is not set; Slack alerts disabled")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		if err := w.check(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("monitor alert failed: %s", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
