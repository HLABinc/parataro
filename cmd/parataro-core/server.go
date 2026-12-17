package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/HLABinc/parataro/internal/parataro"
)

const (
	defaultRequestTimeout  = 90 * time.Second
	defaultBodyReadTimeout = 10 * time.Second
	defaultMaxRequestBytes = 1 << 20
	shutdownGrace          = 5 * time.Second
)

type serverConfig struct {
	socketPath string
	handler    http.Handler
}

type toolHandler struct {
	core        *parataro.Core
	timeout     time.Duration
	bodyTimeout time.Duration
	maxBytes    int64
	log         *slog.Logger
}

func newToolHandler(core *parataro.Core, timeout time.Duration, maxBytes int64, logger *slog.Logger) http.Handler {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxRequestBytes
	}
	if logger == nil {
		logger = slog.Default()
	}
	bodyTimeout := defaultBodyReadTimeout
	if timeout < bodyTimeout {
		bodyTimeout = timeout
	}
	return &toolHandler{core: core, timeout: timeout, bodyTimeout: bodyTimeout, maxBytes: maxBytes, log: logger}
}

func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := encodeJSON(v)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (h *toolHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := http.StatusOK
	defer func() {
		// Log only routing metadata: never headers, tokens, args or bodies.
		h.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", status,
			"duration_ms", time.Since(start).Milliseconds())
	}()
	isRPC := r.URL.Path == "/rpc"
	fail := func(code int, msg string) {
		status = code
		if isRPC {
			writeJSON(w, code, map[string]any{"ok": false, "error": msg})
			return
		}
		writeJSON(w, code, map[string]any{"error": msg})
	}
	failDecode := func(err error) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			fail(http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		var netErr net.Error
		if errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			fail(http.StatusRequestTimeout, "request body timeout")
			return
		}
		fail(http.StatusBadRequest, "invalid request")
	}
	if r.URL.Path != "/tool" && !isRPC {
		fail(http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.bodyTimeout > 0 {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(h.bodyTimeout)); err == nil {
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
	}
	body := http.MaxBytesReader(w, r.Body, h.maxBytes)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.UseNumber()
	decode := func(v any) bool {
		if err := dec.Decode(v); err != nil {
			failDecode(err)
			return false
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			failDecode(err)
			return false
		}
		return true
	}
	var call func(context.Context) (map[string]any, error)
	if isRPC {
		var req parataro.RPCRequest
		if !decode(&req) {
			return
		}
		call = func(ctx context.Context) (map[string]any, error) { return h.core.CallRPC(ctx, req) }
	} else {
		var req parataro.ToolRequest
		if !decode(&req) {
			return
		}
		call = func(ctx context.Context) (map[string]any, error) { return h.core.CallTool(ctx, req) }
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	result, err := call(ctx)
	if err != nil {
		switch {
		case isRPC && errors.Is(err, parataro.ErrUnsupportedRPCOp):
			fail(http.StatusBadRequest, "unsupported rpc op")
		case !isRPC && errors.Is(err, parataro.ErrUnsupportedTool):
			fail(http.StatusBadRequest, "unsupported tool")
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			fail(http.StatusGatewayTimeout, "request timed out")
		case errors.Is(ctx.Err(), context.Canceled):
			fail(http.StatusServiceUnavailable, "request cancelled")
		default:
			fail(http.StatusInternalServerError, "internal error")
		}
		return
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		fail(http.StatusGatewayTimeout, "request timed out")
		return
	case errors.Is(ctx.Err(), context.Canceled):
		fail(http.StatusServiceUnavailable, "request cancelled")
		return
	}
	status = http.StatusOK
	writeJSON(w, http.StatusOK, result)
}

func checkSocketDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("socket directory %s is a symlink; use a real directory (fix: set PARATARO_CORE_SOCKET under a real directory)", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("socket directory %s is not a directory; create a directory (fix: mkdir -p %s)", dir, dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine owner of socket directory %s", dir)
	}
	uid := os.Getuid()
	if int(st.Uid) != uid {
		return fmt.Errorf("socket directory %s is owned by uid %d, want current uid %d (fix: chown %d %s)", dir, st.Uid, uid, uid, dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("socket directory %s is group or world-writable (mode %04o); fix: chmod go-w %s", dir, fi.Mode().Perm(), dir)
	}
	return nil
}

func lockSocket(path string) (*os.File, error) {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("socket %s is already served by another process", path)
		}
		return nil, fmt.Errorf("lock socket %s: %w", path, err)
	}
	return f, nil
}

// lockedListener closes the listener before releasing the startup lock so a
// replacement process cannot race with socket removal.
type lockedListener struct {
	net.Listener
	lockFile *os.File
	once     sync.Once
	err      error
}

func (l *lockedListener) Close() error {
	l.once.Do(func() {
		l.err = l.Listener.Close()
		_ = syscall.Flock(int(l.lockFile.Fd()), syscall.LOCK_UN)
		_ = l.lockFile.Close()
	})
	return l.err
}

// listenUnix binds a 0600 Unix socket, replacing only a stale one with no live
// server. A socket another live process is serving is never unlinked.
func listenUnix(path string) (net.Listener, error) {
	if path == "" {
		return nil, errors.New("socket path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := checkSocketDir(dir); err != nil {
		return nil, err
	}
	lock, err := lockSocket(path)
	if err != nil {
		return nil, err
	}
	unlock := func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			unlock()
			return nil, fmt.Errorf("socket path %s exists and is not a socket", path)
		}
		c, derr := net.DialTimeout("unix", path, time.Second)
		if derr == nil {
			c.Close()
			unlock()
			return nil, fmt.Errorf("socket %s is already served by another process", path)
		}
		if !errors.Is(derr, syscall.ECONNREFUSED) && !errors.Is(derr, syscall.ENOENT) {
			unlock()
			return nil, derr
		}
		if err := os.Remove(path); err != nil {
			unlock()
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		unlock()
		return nil, err
	}
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	listener, err := net.Listen("unix", path)
	if err != nil {
		unlock()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		unlock()
		return nil, err
	}
	return &lockedListener{Listener: listener, lockFile: lock}, nil
}

func serve(ctx context.Context, cfg serverConfig, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.handler == nil {
		cfg.handler = http.NotFoundHandler()
	}
	listener, err := listenUnix(cfg.socketPath)
	if err != nil {
		return err
	}
	defer listener.Close()
	baseCtx, cancelBase := context.WithCancel(ctx)
	defer cancelBase()
	srv := &http.Server{
		Handler:           cfg.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	logger.Info("parataro-core ready", "socket", cfg.socketPath)
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	err = <-serveErr
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
