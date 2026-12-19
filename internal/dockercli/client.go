// Package dockercli implements the Hermes Docker CLI subset over the boxd socket.
package dockercli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
)

const DefaultSocket = "/run/parataro-box/boxd.sock"

// Run handles one invocation; the caller exits with the returned status.
func Run(args []string, socket string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd, err := parse(args, os.LookupEnv)
	if err != nil {
		return daemonError(stderr, err.Error(), 125)
	}
	if socket == "" {
		socket = DefaultSocket
	}
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return daemonError(stderr, fmt.Sprintf("cannot connect to boxd: %v", err), cmd.failureCode())
	}
	defer conn.Close()
	if cmd.Op == boxproto.OpVersion {
		if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
			return daemonError(stderr, err.Error(), 1)
		}
	}
	if err := boxproto.WriteJSONLine(conn, cmd.request); err != nil {
		return daemonError(stderr, err.Error(), cmd.failureCode())
	}
	reader := bufio.NewReader(conn)
	var res boxproto.Response
	if err := boxproto.ReadJSONLine(reader, &res); err != nil {
		return daemonError(stderr, err.Error(), cmd.failureCode())
	}
	if !res.OK || res.NotFound {
		if res.NotFound {
			return cmd.notFound(res.Error, stderr)
		}
		msg := res.Error
		if msg == "" {
			msg = "boxd rejected the request"
		}
		return daemonError(stderr, msg, cmd.failureCode())
	}
	if cmd.Op == boxproto.OpExec || (cmd.Run != nil && !cmd.Run.Detach && cmd.Run.Stdin) {
		if (cmd.Exec != nil && cmd.Exec.Stdin) || (cmd.Run != nil && cmd.Run.Stdin) {
			// A remote exit must not wait for a blocked read on the client's stdin.
			go forwardStdin(conn, stdin)
		}
		return streamOutput(reader, stdout, stderr)
	}
	if cmd.pull && len(res.Images) == 0 {
		return cmd.notFound("", stderr)
	}
	code, err := printResponse(cmd, res, stdout, stderr)
	if err != nil {
		return daemonError(stderr, err.Error(), cmd.failureCode())
	}
	return code
}

func (cmd command) failureCode() int {
	if cmd.Op == boxproto.OpRun {
		return 125
	}
	return 1
}

func (cmd command) notFound(responseError string, stderr io.Writer) int {
	if cmd.Op == boxproto.OpImageInspect || cmd.Op == boxproto.OpRun {
		image := ""
		if cmd.Run != nil {
			image = cmd.Run.Image
		} else if len(cmd.IDs) != 0 {
			image = cmd.IDs[0]
		}
		if responseError == "" {
			responseError = "No such image: " + image
		}
		return daemonError(stderr, responseError, cmd.failureCode())
	}
	var target string
	if cmd.Exec != nil {
		target = cmd.Exec.Container
	} else if len(cmd.IDs) != 0 {
		target = cmd.IDs[0]
		for _, id := range cmd.IDs {
			if strings.HasSuffix(responseError, ": "+id) {
				target = id
				break
			}
		}
	}
	fmt.Fprintf(stderr, "Error: No such container: %s\n", target)
	return 1
}

func daemonError(stderr io.Writer, message string, code int) int {
	const prefix = "docker: Error response from daemon: "
	fmt.Fprintln(stderr, prefix+strings.TrimPrefix(strings.TrimRight(message, "\r\n"), prefix))
	return code
}

func forwardStdin(conn io.Writer, stdin io.Reader) {
	buf := make([]byte, 32<<10)
	for stdin != nil {
		n, err := stdin.Read(buf)
		if n > 0 && boxproto.WriteFrame(conn, boxproto.FrameStdin, buf[:n]) != nil {
			return
		}
		if err != nil {
			break
		}
	}
	// EOF only closes the guest process's stdin. The socket stays open for its output/exit.
	_ = boxproto.WriteFrame(conn, boxproto.FrameStdinClose, nil)
}

func streamOutput(reader io.Reader, stdout, stderr io.Writer) int {
	for {
		kind, data, err := boxproto.ReadFrame(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("boxd disconnected before sending an exit status: %w", err)
			}
			return daemonError(stderr, err.Error(), 126)
		}
		switch kind {
		case boxproto.FrameStdout:
			_, err = stdout.Write(data)
		case boxproto.FrameStderr:
			_, err = stderr.Write(data)
		case boxproto.FrameExit:
			if len(data) != 4 {
				return daemonError(stderr, "invalid boxd exit frame", 126)
			}
			return boxproto.ExitCode(data)
		case boxproto.FrameError:
			return daemonError(stderr, string(data), 126)
		default:
			return daemonError(stderr, fmt.Sprintf("unexpected boxd frame type %d", kind), 126)
		}
		if err != nil {
			return daemonError(stderr, err.Error(), 126)
		}
	}
}
