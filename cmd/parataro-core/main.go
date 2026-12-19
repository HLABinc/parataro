// parataro-core hosts the parataro tools over a Unix socket. The Python plugin
// proxies enabled tools to it and falls back to its own implementation.
package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/HLABinc/parataro/internal/parataro"
)

func socketPath() string {
	if v := os.Getenv("PARATARO_CORE_SOCKET"); v != "" {
		return v
	}
	return "/run/parataro-core/core.sock"
}

func databasePath() (string, error) {
	home := os.Getenv("HERMES_HOME")
	if home == "" {
		return "", errors.New("HERMES_HOME is required")
	}
	return filepath.Join(home, "plugin-data", "parataro", "data.db"), nil
}

// parseEnv reads KEY=VALUE lines like Hermes (python-dotenv): blanks and #
// comments are ignored, an optional "export " prefix and surrounding
// whitespace are dropped, a UTF-8 BOM on the first line is stripped, unquoted
// inline comments (# after space/tab) are removed, and lines with mismatched
// quotes are ignored. Later lines win.
func parseEnv(r io.Reader) (map[string]string, error) {
	env := map[string]string{}
	scanner := bufio.NewScanner(r)
	first := true
	for scanner.Scan() {
		line := scanner.Text()
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			line = strings.TrimSpace(rest)
		}
		key, raw, found := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			continue
		}
		value, ok := parseEnvValue(raw)
		if !ok {
			continue
		}
		env[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return env, nil
}

// parseEnvValue parses the right-hand side of one assignment. It returns false
// when the line should be ignored (mismatched quote or trailing junk after a
// quoted value).
func parseEnvValue(raw string) (string, bool) {
	spaced := strings.TrimLeft(raw, " \t")
	if len(spaced) < len(raw) && strings.HasPrefix(spaced, "#") {
		return "", true // KEY= # comment
	}
	v := spaced
	if v == "" {
		return "", true
	}
	if v[0] == '"' || v[0] == '\'' {
		quote := v[0]
		i := 1
		for i < len(v) {
			if v[i] == '\\' && i+1 < len(v) {
				i += 2
				continue
			}
			if v[i] == quote {
				break
			}
			i++
		}
		if i >= len(v) {
			return "", false // mismatched quote
		}
		rest := strings.TrimLeft(v[i+1:], " \t")
		if rest != "" && rest[0] != '#' {
			return "", false // only whitespace or a comment may follow the closing quote
		}
		return v[1:i], true
	}
	for i := 1; i < len(v); i++ {
		if v[i] == '#' && (v[i-1] == ' ' || v[i-1] == '\t') {
			v = v[:i]
			break
		}
	}
	return strings.TrimSpace(v), true
}

// loadEnv applies $HERMES_HOME/.env like Hermes (override=True): values in the
// file override inherited environment variables, including empty ones, except
// the boot-critical HERMES_HOME and PARATARO_CORE_SOCKET. A missing file is not
// an error. Values are never logged.
func loadEnv(home string) error {
	if home == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(home, ".env"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	env, err := parseEnv(f)
	if err != nil {
		return err
	}
	for key, value := range env {
		if key == "HERMES_HOME" || key == "PARATARO_CORE_SOCKET" {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

// parseMonthlyTokenCap disables the cap for empty, zero and negative values.
// Errors omit the input so a misconfigured secret is never logged.
func parseMonthlyTokenCap(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.New("invalid PARATARO_MONTHLY_TOKEN_CAP")
	}
	if v <= 0 {
		return 0, nil
	}
	return v, nil
}

// buildLakeResolver wires Lake only when LAKE_MCP_URL is configured. The Slack
// bridge does one form request with no retries and never logs LAKE_MCP_TOKEN.
func buildLakeResolver(slack *parataro.SlackClient) *parataro.LakeResolver {
	url := strings.TrimSpace(os.Getenv("LAKE_MCP_URL"))
	if url == "" {
		return nil
	}
	noRetries := 0
	return &parataro.LakeResolver{
		URL:   url,
		Token: os.Getenv("LAKE_MCP_TOKEN"),
		Slack: func(ctx context.Context, method string, params map[string]string) (map[string]any, error) {
			p := make(map[string]any, len(params))
			for k, v := range params {
				p[k] = v
			}
			return slack.Call(ctx, method, p, parataro.SlackCallOptions{Form: true, Retries: &noRetries})
		},
	}
}

// sweepLoop sweeps expired cache files immediately, then every interval until
// ctx is canceled. Errors are logged and never stop the daemon.
func sweepLoop(ctx context.Context, files *parataro.Files, interval time.Duration, logger *slog.Logger) {
	sweep := func() {
		if _, err := files.Sweep(time.Now(), parataro.FilesSweepMaxAge); err != nil {
			logger.Warn("parataro-core", "warning", "cache sweep failed", "error", err)
		}
	}
	sweep()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	if err := loadEnv(os.Getenv("HERMES_HOME")); err != nil {
		logger.Warn("parataro-core", "warning", "could not load .env", "error", err)
	}
	home := os.Getenv("HERMES_HOME")
	db, err := databasePath()
	if err != nil {
		logger.Error("parataro-core", "error", err)
		os.Exit(1)
	}
	store, err := parataro.OpenStore(db)
	if err != nil {
		logger.Error("parataro-core", "error", err)
		os.Exit(1)
	}
	slack := &parataro.SlackClient{Token: os.Getenv("SLACK_BOT_TOKEN")}
	var jev *parataro.JevClient
	if strings.TrimSpace(os.Getenv("PARATARO_JEV_API_KEY")) != "" {
		jev = &parataro.JevClient{}
	}
	tokenCap, err := parseMonthlyTokenCap(os.Getenv("PARATARO_MONTHLY_TOKEN_CAP"))
	if err != nil {
		logger.Warn("parataro-core", "warning", "monthly token cap disabled", "error", err)
	}
	files := &parataro.Files{Home: home, Slack: slack}
	core := &parataro.Core{
		Slack:           slack,
		Store:           store,
		Files:           files,
		TemplatesDir:    filepath.Join(home, "parataro"),
		StoppedPath:     filepath.Join(home, "parataro.stopped"),
		Jev:             jev,
		Lake:            buildLakeResolver(slack),
		OpsChannel:      strings.TrimSpace(os.Getenv("PARATARO_OPS_CHANNEL")),
		MonthlyTokenCap: tokenCap,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sweepLoop(ctx, files, 10*time.Minute, logger)
	handler := newToolHandler(core, defaultRequestTimeout, defaultMaxRequestBytes, logger)
	if err := serve(ctx, serverConfig{socketPath: socketPath(), handler: handler}, logger); err != nil {
		logger.Error("parataro-core", "error", err)
		os.Exit(1)
	}
}
