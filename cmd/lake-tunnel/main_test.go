package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var fakeSSH string

// TestMain はテスト用の ssh を一度だけ組む(testdata/fakessh)。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lake-tunnel-test")
	if err != nil {
		panic(err)
	}
	fakeSSH = filepath.Join(dir, "fakessh")
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", fakeSSH, "./testdata/fakessh")
	if out, err := build.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		panic("build fakessh: " + err.Error() + "\n" + string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// echoServer は受け取ったものをそのまま返し、EOF で閉じる。
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// startTunnel は tunnel を 127.0.0.1 の空きポートで動かし、そのアドレスと ssh の記録先を返す。
func startTunnel(t *testing.T, echoAddr string) (addr, logDir string) {
	t.Helper()
	relay, err := relayScript(echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	logDir = t.TempDir()
	t.Setenv("FAKE_SSH_ECHO_ADDR", echoAddr)
	t.Setenv("FAKE_SSH_LOG", logDir)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{listen: ln.Addr().String(), target: echoAddr, sshHost: "nas", sshPath: fakeSSH, relay: relay}
	go serve(ln, cfg)
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String(), logDir
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c.(*net.TCPConn)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// 半閉じまで通る往復と、ssh に渡す引数。
func TestRelay(t *testing.T) {
	addr, logDir := startTunnel(t, echoServer(t))
	c := dial(t, addr)

	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}

	// 送信を閉じても、返事は受け取れる(半閉じ)
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("want EOF after half-close, got n=%d err=%v", n, err)
	}

	waitFor(t, "ssh args", func() bool {
		_, err := os.Stat(filepath.Join(logDir, "args"))
		return err == nil
	})
	args := readFile(t, filepath.Join(logDir, "args"))
	for _, want := range []string{"BatchMode=yes", "LogLevel=ERROR", "\nnas\n", `python3 -c "import base64;exec(base64.b64decode('`} {
		if !strings.Contains(args, want) {
			t.Errorf("ssh args missing %q:\n%s", want, args)
		}
	}
}

func TestConcurrent(t *testing.T) {
	addr, _ := startTunnel(t, echoServer(t))

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", addr)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			msg := []byte("ping-" + strconv.Itoa(i))
			if _, err := c.Write(msg); err != nil {
				errs <- err
				return
			}
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(c, got); err != nil {
				errs <- err
				return
			}
			if string(got) != string(msg) {
				errs <- errors.New("echo mismatch: " + string(got))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// 相手が切れたら ssh は残さない。
func TestClientCloseKillsChild(t *testing.T) {
	addr, logDir := startTunnel(t, echoServer(t))
	c := dial(t, addr)
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(logDir, "pid")
	waitFor(t, "ssh pid", func() bool {
		_, err := os.Stat(pidPath)
		return err == nil
	})
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidPath)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ssh child to exit", func() bool {
		p, err := os.FindProcess(pid)
		if err != nil {
			return true
		}
		return errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
	})
}

// リモート側が先に閉じたら、こちらの相手にも EOF を返す。
func TestRemoteCloseEndsConnection(t *testing.T) {
	t.Setenv("FAKE_SSH_EXIT_AFTER_MS", "100")
	addr, _ := startTunnel(t, echoServer(t))
	c := dial(t, addr)
	if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("want EOF after remote close, got n=%d err=%v", n, err)
	}
}

func TestRelayScript(t *testing.T) {
	script, err := relayScript("172.18.0.3:8130")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, `socket.create_connection(("172.18.0.3",8130))`) {
		t.Fatalf("target not embedded:\n%s", script)
	}
	for _, bad := range []string{"172.18.0.3", "172.18.0.3:http", "127.0.0.1:0"} {
		if _, err := relayScript(bad); err == nil {
			t.Errorf("want error for %q", bad)
		}
	}
}
