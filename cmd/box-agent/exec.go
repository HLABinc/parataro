//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
	"golang.org/x/sys/unix"
)

const opPing = "ping"

func serve(conn io.ReadWriteCloser) {
	defer conn.Close()
	// Bound the request before allocating/decoding it; keep buffered frame bytes.
	r := bufio.NewReaderSize(conn, boxproto.MaxFrame)
	line, err := r.ReadSlice('\n')
	var req boxproto.Request
	if err != nil || json.Unmarshal(line, &req) != nil {
		_ = boxproto.WriteJSONLine(conn, boxproto.Response{Error: "invalid request"})
		return
	}
	switch req.Op {
	case opPing:
		_ = boxproto.WriteJSONLine(conn, boxproto.Response{OK: true})
	case boxproto.OpExec:
		if req.Exec == nil || len(req.Exec.Cmd) == 0 || req.Exec.Cmd[0] == "" {
			_ = boxproto.WriteJSONLine(conn, boxproto.Response{Error: "exec requires a command"})
			return
		}
		if boxproto.WriteJSONLine(conn, boxproto.Response{OK: true}) == nil {
			runExec(conn, r, req.Exec)
		}
	default:
		_ = boxproto.WriteJSONLine(conn, boxproto.Response{Error: "unknown operation"})
	}
}

func runExec(conn io.ReadWriteCloser, r io.Reader, spec *boxproto.ExecSpec) {
	ctx, cancel := context.WithCancel(context.Background())
	var finished atomic.Bool
	// After the command exits, boxd closes the stream; that must not kill `nohup … &` children (docker keeps them).
	defer func() {
		if !finished.Load() {
			cancel()
		}
	}()
	disconnect := func() {
		if finished.Load() {
			_ = conn.Close()
			return
		}
		cancel()
		_ = conn.Close() // also unblock any writer in Wait
	}
	cmd, err := command(ctx, spec)
	if err != nil {
		_ = boxproto.WriteFrame(conn, boxproto.FrameError, []byte(err.Error()))
		return
	}
	var stdin *os.File
	if spec.Stdin {
		var childStdin *os.File
		childStdin, stdin, err = os.Pipe()
		if err != nil {
			_ = boxproto.WriteFrame(conn, boxproto.FrameError, []byte(err.Error()))
			return
		}
		defer stdin.Close()
		cmd.Stdin = childStdin
		err = startExec(cmd, conn, disconnect)
		_ = childStdin.Close()
	} else {
		// nil Stdin tells os/exec to use /dev/null.
		err = startExec(cmd, conn, disconnect)
	}
	if err != nil {
		_ = boxproto.WriteFrame(conn, boxproto.FrameError, []byte(err.Error()))
		return
	}
	if peer, ok := conn.(interface{ waitForPeerShutdown() }); ok && spec.Stdin {
		// The frame reader might be blocked writing to the child's stdin pipe.
		go func() {
			peer.waitForPeerShutdown()
			disconnect()
		}()
	}
	go func() {
		input := stdin
		for {
			typ, data, err := boxproto.ReadFrame(r)
			if err != nil {
				disconnect()
				return
			}
			switch typ {
			case boxproto.FrameStdin:
				if input != nil {
					if _, err := input.Write(data); err != nil {
						_ = input.Close()
						input = nil // Keep reading to detect disconnect.
					}
				}
			case boxproto.FrameStdinClose:
				if len(data) == 0 {
					if input != nil {
						_ = input.Close()
						input = nil
					}
					continue
				}
				fallthrough
			default:
				disconnect()
				return
			}
		}
	}()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return
	}
	finished.Store(true)
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		code := status.ExitStatus()
		if status.Signaled() {
			code = 128 + int(status.Signal())
		}
		_ = boxproto.WriteFrame(conn, boxproto.FrameExit, boxproto.ExitPayload(code))
	} else if err != nil {
		_ = boxproto.WriteFrame(conn, boxproto.FrameError, []byte(err.Error()))
	}
}

func startExec(cmd *exec.Cmd, conn io.Writer, disconnect func()) error {
	var mu sync.Mutex
	stream := func(typ byte) frameWriter {
		return func(p []byte) (int, error) {
			mu.Lock()
			err := boxproto.WriteFrame(conn, typ, p)
			mu.Unlock()
			if err != nil {
				disconnect()
				return 0, err
			}
			return len(p), nil
		}
	}
	cmd.Stdout = stream(boxproto.FrameStdout)
	cmd.Stderr = stream(boxproto.FrameStderr)
	return cmd.Start()
}

type frameWriter func([]byte) (int, error)

func (w frameWriter) Write(p []byte) (int, error) { return w(p) }

func command(ctx context.Context, spec *boxproto.ExecSpec) (*exec.Cmd, error) {
	env := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME": "/root", "LANG": "C.UTF-8", "TZ": "Asia/Tokyo",
		"PARATARO_TOKEN_URL": "http://google-token:8080/token",
	}
	for k, v := range spec.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, '\x00') {
			return nil, fmt.Errorf("invalid environment key %q or value", k)
		}
		env[k] = v
	}
	dir := spec.WorkingDir
	if dir == "" {
		dir = "/"
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	path, err := executable(spec.Cmd[0], dir, env["PATH"])
	if err != nil {
		return nil, err
	}
	cred, err := credential(spec.User)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, spec.Cmd[1:]...)
	cmd.Args[0] = spec.Cmd[0]
	cmd.Dir = dir
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cred}
	cmd.Cancel = func() error {
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL); errors.Is(err, unix.ESRCH) {
			return os.ErrProcessDone
		} else {
			return err
		}
	}
	// Don't hang if a background child inherits the output pipes.
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

func executable(name, dir, path string) (string, error) {
	absolute := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	if strings.ContainsRune(name, '/') {
		return absolute(name), nil
	}
	for p := range strings.SplitSeq(path, string(os.PathListSeparator)) {
		candidate := absolute(filepath.Join(p, name))
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s: %w", name, exec.ErrNotFound)
}

func credential(name string) (*syscall.Credential, error) {
	if name == "" || name == "root" {
		name = "0:0"
	}
	uid, gid, numeric := strings.Cut(name, ":")
	if !numeric {
		var u *user.User
		var err error
		if _, parseErr := strconv.ParseUint(name, 10, 32); parseErr == nil {
			u, err = user.LookupId(name)
			if err != nil {
				u = &user.User{Uid: name, Gid: "0"}
			}
		} else {
			u, err = user.Lookup(name)
			if err != nil {
				return nil, err
			}
		}
		uid, gid = u.Uid, u.Gid
	}
	u, uerr := strconv.ParseUint(uid, 10, 32)
	g, gerr := strconv.ParseUint(gid, 10, 32)
	if uerr != nil || gerr != nil || u == 1<<32-1 || g == 1<<32-1 {
		return nil, fmt.Errorf("invalid user %q: expected a name or numeric uid:gid", name)
	}
	// A non-root native test cannot clear supplementary groups with setgroups.
	if os.Geteuid() != 0 && int(u) == os.Geteuid() && int(g) == os.Getegid() {
		return nil, nil
	}
	return &syscall.Credential{Uid: uint32(u), Gid: uint32(g)}, nil
}
