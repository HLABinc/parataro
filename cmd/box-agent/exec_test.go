//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
	"golang.org/x/sys/unix"
)

func connect(t *testing.T) (net.Conn, *bufio.Reader, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		if c, err := ln.Accept(); err == nil {
			serve(c)
		}
	}()
	c, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c, bufio.NewReader(c), done
}

func request(t *testing.T, c net.Conn, r *bufio.Reader, req boxproto.Request) {
	t.Helper()
	if err := boxproto.WriteJSONLine(c, req); err != nil {
		t.Fatal(err)
	}
	ok(t, r)
}

func ok(t *testing.T, r *bufio.Reader) {
	t.Helper()
	var resp boxproto.Response
	if err := boxproto.ReadJSONLine(r, &resp); err != nil || !resp.OK {
		t.Fatalf("response = %+v: %v", resp, err)
	}
}

func execReq(argv ...string) boxproto.Request {
	return boxproto.Request{Op: boxproto.OpExec, Exec: &boxproto.ExecSpec{
		Cmd: argv, User: fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid()),
	}}
}

func outputs(t *testing.T, r *bufio.Reader) (out, stderr string, code int) {
	t.Helper()
	var stdout, errout strings.Builder
	for {
		typ, p, err := boxproto.ReadFrame(r)
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case boxproto.FrameStdout:
			stdout.Write(p)
		case boxproto.FrameStderr:
			errout.Write(p)
		case boxproto.FrameExit:
			return stdout.String(), errout.String(), boxproto.ExitCode(p)
		default:
			t.Fatalf("unexpected frame %d (%q)", typ, p)
		}
	}
}

func TestPing(t *testing.T) {
	c, r, _ := connect(t)
	request(t, c, r, boxproto.Request{Op: opPing})
}

func TestExec(t *testing.T) {
	c, r, _ := connect(t)
	req := execReq("check", "literal; exit 99")
	req.Exec.WorkingDir = t.TempDir()
	req.Exec.Env = map[string]string{"PATH": ".", "GREETING": "hello"}
	if err := os.WriteFile(filepath.Join(req.Exec.WorkingDir, "check"), []byte(`#!/bin/sh
IFS= read -r line && exit 99
printf '%s %s %s\n' "$GREETING" "$1" "${PWD##*/}"
printf 'oops\n' >&2
exit 7
`), 0700); err != nil {
		t.Fatal(err)
	}
	request(t, c, r, req)
	out, stderr, code := outputs(t, r)
	if want := "hello literal; exit 99 " + filepath.Base(req.Exec.WorkingDir) + "\n"; out != want || stderr != "oops\n" || code != 7 {
		t.Fatalf("stdout=%q stderr=%q exit=%d", out, stderr, code)
	}
}

func TestStdin(t *testing.T) {
	c, r, _ := connect(t)
	req := execReq("cat")
	req.Exec.Stdin = true
	var wire bytes.Buffer
	for _, err := range []error{
		boxproto.WriteJSONLine(&wire, req),
		boxproto.WriteFrame(&wire, boxproto.FrameStdin, []byte("hello\x00world\n")),
		boxproto.WriteFrame(&wire, boxproto.FrameStdinClose, nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Send request and frames together to verify buffered frame bytes survive.
	if _, err := wire.WriteTo(c); err != nil {
		t.Fatal(err)
	}
	ok(t, r)
	out, stderr, code := outputs(t, r)
	if out != "hello\x00world\n" || stderr != "" || code != 0 {
		t.Fatalf("stdout=%q stderr=%q exit=%d", out, stderr, code)
	}
}

func TestSignal(t *testing.T) {
	c, r, _ := connect(t)
	request(t, c, r, execReq("sh", "-c", `kill -TERM "$$"`))
	_, _, code := outputs(t, r)
	if code != 143 {
		t.Fatalf("exit=%d, want 143", code)
	}
}

func TestStartFailure(t *testing.T) {
	c, r, _ := connect(t)
	request(t, c, r, execReq(filepath.Join(t.TempDir(), "missing")))
	if typ, p, err := boxproto.ReadFrame(r); err != nil || typ != boxproto.FrameError || !bytes.Contains(p, []byte("missing")) {
		t.Fatalf("frame=%d payload=%q error=%v", typ, p, err)
	}
}

func TestDisconnect(t *testing.T) {
	c, r, done := connect(t)
	request(t, c, r, execReq("sh", "-c", `echo "$$"; sleep 1000 & wait`))
	typ, p, err := boxproto.ReadFrame(r)
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(p)))
	if err != nil || typ != boxproto.FrameStdout || parseErr != nil || pid <= 1 {
		t.Fatalf("frame=%d pid=%q error=%v", typ, p, err)
	}
	t.Cleanup(func() { _ = unix.Kill(-pid, unix.SIGKILL) })
	_ = c.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exec survived disconnect")
	}
	if err := unix.Kill(pid, 0); err != unix.ESRCH {
		t.Fatalf("pid %d: got %v, want ESRCH", pid, err)
	}
}
