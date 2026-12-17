// parataro-core hosts the read-only parataro tools over a Unix socket. It is
// not wired into the Python plugin yet; the plugin stays authoritative.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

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

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)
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
	core := &parataro.Core{
		Slack: &parataro.SlackClient{Token: os.Getenv("SLACK_BOT_TOKEN")},
		Store: store,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handler := newToolHandler(core, defaultRequestTimeout, defaultMaxRequestBytes, logger)
	if err := serve(ctx, serverConfig{socketPath: socketPath(), handler: handler}, logger); err != nil {
		logger.Error("parataro-core", "error", err)
		os.Exit(1)
	}
}
