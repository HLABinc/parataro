package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

type processLauncher struct {
	work string
	lock *os.File
}

type processGuest struct {
	pid  int
	sock string
	done chan struct{}
	code int
}

func (l processLauncher) Start(id string, cfg guestConfig) (guest, error) {
	cfg.Socket = filepath.Join(l.work, id+".sock")
	cfg.Delta = filepath.Join(l.work, id+".delta")
	payload, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "guest")
	cmd.Stdin = strings.NewReader(string(payload))
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{l.lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	g := &processGuest{sock: cfg.Socket, done: make(chan struct{})}
	started := make(chan error)
	go func() {
		// Linux delivers Pdeathsig when the creating thread dies, not just when boxd dies.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		g.pid = cmd.Process.Pid
		started <- nil
		err := cmd.Wait()
		g.code = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			g.code = 128 + int(status.Signal())
		}
		if err != nil && g.code < 0 {
			g.code = 1
		}
		removeGuestFile(cfg.Socket)
		removeGuestFile(cfg.Delta)
		close(g.done)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	return g, nil
}

func removeGuestFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("remove guest file", "error", err)
	}
}

func (g *processGuest) Dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", g.sock)
}
func (g *processGuest) Done() <-chan struct{} { return g.done }
func (g *processGuest) ExitCode() int         { return g.code }
func (g *processGuest) Kill() error {
	// Ignore races with a child that already exited: the wait still collects its status.
	if err := syscall.Kill(-g.pid, syscall.SIGKILL); err != syscall.ESRCH {
		return err
	}
	return nil
}
