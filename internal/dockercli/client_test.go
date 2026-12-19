package dockercli

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
)

// macOS limits Unix socket paths to ~104 bytes (t.TempDir can exceed that).
func fakeBoxd(t *testing.T, handle func(net.Conn, *bufio.Reader, request) error) (string, <-chan error) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := dir + "/s"
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	if err := l.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			conn, err := l.AcceptUnix()
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			r := bufio.NewReader(conn)
			var req request
			if err := boxproto.ReadJSONLine(r, &req); err != nil {
				return err
			}
			return handle(conn, r, req)
		}()
	}()
	return path, done
}

func checkServer(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("fake boxd timed out")
	}
}

func TestStreaming(t *testing.T) {
	for _, op := range []string{"exec", "run"} {
		t.Run(op, func(t *testing.T) {
			input := bytes.Repeat([]byte{0, 255, 'x', '\r', '\n'}, 18000)
			out := []byte{0, 254, '\r', '\n'}
			errout := []byte{255, '!', 0}
			argv := []string{"exec", "-i", cid, "bash", "-c", "cat"}
			if op == "run" {
				argv = []string{"run", "--rm", "-i", "--entrypoint", "", image, "cat"}
			}
			path, done := fakeBoxd(t, func(conn net.Conn, r *bufio.Reader, req request) error {
				if req.Op != op || (op == "exec" && (req.Exec == nil || !req.Exec.Stdin || req.Exec.Container != cid)) ||
					(op == "run" && (req.Run == nil || !req.Run.Stdin || !req.Run.AutoRemove || req.Run.Detach || req.Run.Entrypoint == nil || *req.Run.Entrypoint != "")) {
					return fmt.Errorf("unexpected request: %+v", req)
				}
				// Write ACK and the first output frame in the same send to check
				// that the client keeps using the reader from the JSON handshake.
				var first bytes.Buffer
				if err := boxproto.WriteJSONLine(&first, boxproto.Response{OK: true}); err != nil {
					return err
				}
				if err := boxproto.WriteFrame(&first, boxproto.FrameStdout, out); err != nil {
					return err
				}
				if _, err := conn.Write(first.Bytes()); err != nil {
					return err
				}
				var in bytes.Buffer
				for {
					kind, data, err := boxproto.ReadFrame(r)
					if err != nil {
						return err
					}
					if kind == boxproto.FrameStdinClose && len(data) == 0 {
						break
					}
					if kind != boxproto.FrameStdin {
						return fmt.Errorf("unexpected stdin frame %d", kind)
					}
					in.Write(data)
				}
				if !bytes.Equal(in.Bytes(), input) {
					return fmt.Errorf("stdin differs (got %d bytes, want %d)", in.Len(), len(input))
				}
				if err := boxproto.WriteFrame(conn, boxproto.FrameStderr, errout); err != nil {
					return err
				}
				return boxproto.WriteFrame(conn, boxproto.FrameExit, boxproto.ExitPayload(42))
			})
			var stdout, stderr bytes.Buffer
			code := Run(argv, path, bytes.NewReader(input), &stdout, &stderr)
			checkServer(t, done)
			checkEqual(t, code, 42)
			checkEqual(t, stdout.Bytes(), out)
			checkEqual(t, stderr.Bytes(), errout)
		})
	}
}

func TestBoxdResponses(t *testing.T) {
	ok := boxproto.Response{OK: true}
	missing := boxproto.Response{NotFound: true, Error: "No such container: gone"}
	const prefix = "docker: Error response from daemon: "
	for _, tc := range []struct {
		name      string
		args      []string
		response  boxproto.Response
		frame     func(io.Writer) error
		code      int
		out, errs string
	}{
		{"version", []string{"version"}, ok, nil, 0, "Docker version 0.1.0 (parataro-box)\n", ""},
		{"detached run", []string{"run", "-d", image}, boxproto.Response{OK: true, ID: cid}, nil, 0, cid + "\n", ""},
		{"run exit", []string{"run", "--rm", image, "sleep", "0"}, boxproto.Response{OK: true, ExitCode: 23, Stdout: "out", Stderr: "err"}, nil, 23, "out", "err"},
		{"pull installed", []string{"pull", image}, boxproto.Response{OK: true, Images: []boxproto.Image{{Id: "sha256:example"}}}, nil, 0, "", ""},
		{"pull missing", []string{"pull", image}, ok, nil, 1, "", prefix + "No such image: " + image + "\n"},
		{"exec missing", []string{"exec", "gone", "true"}, missing, nil, 1, "", "Error: No such container: gone\n"},
		{"inspect missing second target", []string{"inspect", cid, "gone"}, missing, nil, 1, "", "Error: No such container: gone\n"},
		{"stopped", []string{"exec", cid, "true"}, boxproto.Response{Error: "container " + cid + " is not running"}, nil, 1, "", prefix + "container " + cid + " is not running\n"},
		{"frame error", []string{"exec", cid, "true"}, ok, func(w io.Writer) error {
			return boxproto.WriteFrame(w, boxproto.FrameError, []byte("guest went away"))
		}, 126, "", prefix + "guest went away\n"},
		{"noninteractive exec", []string{"exec", cid, "true"}, ok, func(w io.Writer) error {
			return boxproto.WriteFrame(w, boxproto.FrameExit, boxproto.ExitPayload(0))
		}, 0, "", ""},
		{"truncated stream", []string{"exec", cid, "true"}, ok, nil, 126, "", prefix + "boxd disconnected before sending an exit status: EOF\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, done := fakeBoxd(t, func(conn net.Conn, _ *bufio.Reader, req request) error {
				want := tc.args[0]
				if want == "pull" {
					want = boxproto.OpImageInspect
					if len(req.IDs) != 1 || req.IDs[0] != image {
						return fmt.Errorf("unexpected pull request: %+v", req)
					}
				}
				if req.Op != want || (req.Exec != nil && req.Exec.Stdin) {
					return fmt.Errorf("unexpected request: %+v", req)
				}
				if err := boxproto.WriteJSONLine(conn, tc.response); err != nil || tc.frame == nil {
					return err
				}
				return tc.frame(conn)
			})
			var stdout, stderr strings.Builder
			code := Run(tc.args, path, nil, &stdout, &stderr)
			checkServer(t, done)
			checkEqual(t, code, tc.code)
			checkEqual(t, stdout.String(), tc.out)
			checkEqual(t, stderr.String(), tc.errs)
		})
	}
	var stderr strings.Builder
	checkEqual(t, Run([]string{"version"}, t.TempDir()+"/not-listening", nil, io.Discard, &stderr), 1)
}

func TestCLIProcessHelper(t *testing.T) {
	if path := os.Getenv("PARATARO_BOX_TEST_HELPER"); path != "" {
		os.Exit(Run([]string{"exec", "-i", cid, "cat"}, path, os.Stdin, os.Stdout, os.Stderr))
	}
}

func TestExecSignalClosesSocket(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			ready := make(chan struct{})
			path, done := fakeBoxd(t, func(conn net.Conn, r *bufio.Reader, req request) error {
				if req.Exec == nil || !req.Exec.Stdin {
					return fmt.Errorf("expected interactive exec")
				}
				if err := boxproto.WriteJSONLine(conn, boxproto.Response{OK: true}); err != nil {
					return err
				}
				close(ready)
				if _, err := r.ReadByte(); err != io.EOF {
					return fmt.Errorf("expected EOF on socket, got %v", err)
				}
				return nil
			})
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestCLIProcessHelper$")
			cmd.Env = append(os.Environ(), "PARATARO_BOX_TEST_HELPER="+path)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cmd.Process.Kill(); cmd.Wait() }()
			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("server exited before handshake: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("no exec handshake")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			checkServer(t, done)
		})
	}
}
