package boxd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"
)

var guestFile = regexp.MustCompile(`^[a-f0-9]{64}\.(sock|delta)$`)

func Serve(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := checkJIT(); err != nil {
		return err
	}
	if len(filepath.Join(cfg.work, ""+string(make([]byte, 64))+".sock")) > 107 {
		return fmt.Errorf("BOXD_WORK is too long for per-guest unix sockets")
	}
	if err := os.MkdirAll(cfg.work, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.work, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	// Children inherit the lock and receive SIGKILL on parent death. Take the
	// lock before removing leftovers so a previous child cannot still use them.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			break
		} else if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			return fmt.Errorf("lock BOXD_WORK: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
	entries, err := os.ReadDir(cfg.work)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if guestFile.MatchString(e.Name()) {
			if err := os.Remove(filepath.Join(cfg.work, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(cfg.socket), 0750); err != nil {
		return err
	}
	if fi, err := os.Lstat(cfg.socket); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("BOXD_SOCKET exists and is not a socket")
		}
		c, err := net.DialTimeout("unix", cfg.socket, time.Second)
		if err == nil {
			c.Close()
			return fmt.Errorf("BOXD_SOCKET already has a daemon")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return err
		}
		if err := os.Remove(cfg.socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Set before starting any guests; chmod only the public socket afterwards.
	syscall.Umask(0077)
	listener, err := net.Listen("unix", cfg.socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(cfg.socket, 0660); err != nil {
		return err
	}
	s := newServer(cfg, processLauncher{work: cfg.work, lock: lock}, time.Now)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		s.shutdown()
		wg.Wait()
	}()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	wg.Go(func() {
		t := time.NewTicker(min(10*time.Second, cfg.idle))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reap()
			}
		}
	})
	slog.Info("boxd ready", "socket", cfg.socket)
	for {
		c, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() { s.serveConn(ctx, c) })
	}
}

func checkJIT() error {
	p, err := syscall.Mmap(-1, 0, os.Getpagesize(), syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return fmt.Errorf("Roomette requires anonymous RWX mmap: %w", err)
	}
	return syscall.Munmap(p)
}
