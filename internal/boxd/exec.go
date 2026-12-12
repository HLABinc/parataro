package boxd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
)

const guestLost = "guest exited or agent connection lost"

func waitReady(ctx context.Context, g guest) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		c, err := g.Dial(attempt)
		if err == nil {
			deadline, _ := attempt.Deadline()
			_ = c.SetDeadline(deadline)
			if boxproto.WriteJSONLine(c, boxproto.Request{Op: boxproto.OpPing}) == nil {
				var res boxproto.Response
				if boxproto.ReadJSONLine(bufio.NewReader(c), &res) == nil && res.OK {
					c.Close()
					cancel()
					return nil
				}
			}
			c.Close()
		}
		cancel()
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for guest agent: %w", ctx.Err())
		case <-g.Done():
			return fmt.Errorf("guest exited during boot (code %d)", g.ExitCode())
		case <-ticker.C:
		}
	}
}

// run creates a guest. A foreground run with Stdin streams frames on client itself;
// the returned response is only written to client by the non-streaming paths.
func (s *server) run(ctx context.Context, spec *boxproto.RunSpec, client net.Conn, input *bufio.Reader) boxproto.Response {
	cfg, err := s.validate(spec)
	if err != nil {
		return failure(err)
	}
	r, g, err := s.boot(ctx, spec, cfg)
	if err != nil {
		return failure(err)
	}
	startupFailed := func(err error) boxproto.Response {
		if killErr := s.finish(r, true, nil); killErr != nil {
			slog.Error("kill failed guest", "id", r.container.Id, "error", killErr)
		}
		return failure(err)
	}
	if err := waitReady(ctx, g); err != nil {
		return startupFailed(err)
	}
	cmd := boxproto.Request{Op: boxproto.OpExec, Exec: &boxproto.ExecSpec{
		Cmd: command(spec), Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir,
	}}
	c, err := dialExec(ctx, g, cmd)
	if err != nil {
		return startupFailed(err)
	}
	reader := bufio.NewReader(c)
	res := agentResponse(c, reader)
	if !res.OK {
		c.Close()
		return startupFailed(fmt.Errorf("%s", res.Error))
	}
	s.mu.Lock()
	if r.ending || r.guest == nil {
		s.mu.Unlock()
		c.Close()
		return failure(fmt.Errorf("guest exited during boot"))
	}
	r.container.State.Status, r.container.State.Running = "running", true
	r.last = s.now()
	r.container.State.StartedAt = stamp(r.last)
	if !spec.Detach {
		r.active++
	}
	s.mu.Unlock()
	slog.Info("guest ready", "id", r.container.Id)
	if !spec.Detach && spec.Stdin {
		return s.streamRun(ctx, r, c, reader, client, input)
	}
	out := boxproto.Response{OK: true, ID: r.container.Id}
	if client != nil {
		_ = boxproto.WriteJSONLine(client, out)
	}
	if spec.Detach {
		go func() {
			defer c.Close()
			result := collect(reader, false)
			if err := s.finish(r, r.auto, &result.ExitCode); err != nil {
				slog.Error("kill guest", "id", r.container.Id, "error", err)
			}
		}()
		return out
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	out = collect(reader, true)
	out.ID = r.container.Id
	if err := s.finish(r, r.auto, &out.ExitCode); err != nil {
		return failure(err)
	}
	return out
}

// streamRun answers a foreground run that wants stdin: OK, then exec-style frames
// in both directions until the command exits.
func (s *server) streamRun(ctx context.Context, r *record, upstream net.Conn, reader *bufio.Reader, client net.Conn, input *bufio.Reader) boxproto.Response {
	defer upstream.Close()
	out := boxproto.Response{OK: true, ID: r.container.Id}
	if boxproto.WriteJSONLine(client, out) == nil {
		go func() {
			defer upstream.Close()
			// Client frames are already in the boxd->agent wire format.
			_, _ = io.Copy(upstream, input)
		}()
	} else {
		upstream.Close()
	}
	stop := context.AfterFunc(ctx, func() { upstream.Close() })
	defer stop()
	code := forwardFrames(reader, client)
	s.mu.Lock()
	r.active--
	r.last = s.now()
	s.mu.Unlock()
	if err := s.finish(r, r.auto, &code); err != nil {
		return failure(err)
	}
	return out
}

func collect(r *bufio.Reader, keepOutput bool) boxproto.Response {
	var out, stderr strings.Builder
	code := 126
loop:
	for {
		typ, data, err := boxproto.ReadFrame(r)
		if err != nil {
			if keepOutput {
				appendOutput(&stderr, []byte(guestLost))
			}
			break
		}
		switch typ {
		case boxproto.FrameStdout:
			if keepOutput {
				appendOutput(&out, data)
			}
		case boxproto.FrameStderr:
			if keepOutput {
				appendOutput(&stderr, data)
			}
		case boxproto.FrameError:
			if keepOutput {
				appendOutput(&stderr, data)
			}
			break loop
		case boxproto.FrameExit:
			code = boxproto.ExitCode(data)
			break loop
		}
	}
	return boxproto.Response{OK: true, ExitCode: code, Stdout: out.String(), Stderr: stderr.String()}
}

func appendOutput(b *strings.Builder, data []byte) {
	// shortcut: foreground run returns only the first 64 KiB per stream; use exec for streaming.
	b.Write(data[:min(len(data), (64<<10)-b.Len())])
}

func dialExec(ctx context.Context, g guest, req boxproto.Request) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := g.Dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", guestLost)
	}
	deadline, _ := ctx.Deadline()
	_ = c.SetWriteDeadline(deadline)
	if err := boxproto.WriteJSONLine(c, req); err != nil {
		c.Close()
		return nil, fmt.Errorf("%s", guestLost)
	}
	_ = c.SetWriteDeadline(time.Time{})
	return c, nil
}

func agentResponse(c net.Conn, reader *bufio.Reader) boxproto.Response {
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	var res boxproto.Response
	if err := boxproto.ReadJSONLine(reader, &res); err != nil {
		return boxproto.Response{Error: guestLost}
	}
	return res
}

func (s *server) exec(ctx context.Context, client net.Conn, input *bufio.Reader, req boxproto.Request) {
	if req.Exec == nil || len(req.Exec.Cmd) == 0 {
		_ = boxproto.WriteJSONLine(client, boxproto.Response{Error: "exec requires a command"})
		return
	}
	s.mu.Lock()
	r, res := s.resolve(req.Exec.Container)
	var g guest
	if res.OK && r.container.State.Running && !r.ending {
		g = r.guest
		r.active++
	}
	s.mu.Unlock()
	if !res.OK {
		_ = boxproto.WriteJSONLine(client, res)
		return
	}
	if g == nil {
		_ = boxproto.WriteJSONLine(client, boxproto.Response{Error: "Error response from daemon: container " + r.container.Id + " is not running"})
		return
	}
	failStream := func() {
		_ = boxproto.WriteJSONLine(client, boxproto.Response{OK: true})
		_ = boxproto.WriteFrame(client, boxproto.FrameError, []byte(guestLost))
	}
	if g == nil {
		failStream()
		return
	}
	defer func() {
		s.mu.Lock()
		r.active--
		r.last = s.now()
		s.mu.Unlock()
	}()
	upstream, err := dialExec(ctx, g, req)
	if err != nil {
		failStream()
		return
	}
	defer upstream.Close()
	go func() {
		defer upstream.Close()
		_, _ = io.Copy(upstream, input)
	}()
	reader := bufio.NewReader(upstream)
	res = agentResponse(upstream, reader)
	if !res.OK && res.Error == guestLost {
		failStream()
		return
	}
	if boxproto.WriteJSONLine(client, res) != nil || !res.OK {
		return
	}
	forwardFrames(reader, client)
}

// forwardFrames copies guest frames to the client until exit and returns the code.
func forwardFrames(reader *bufio.Reader, client net.Conn) int {
	for {
		typ, data, err := boxproto.ReadFrame(reader)
		if err != nil {
			_ = boxproto.WriteFrame(client, boxproto.FrameError, []byte(guestLost))
			return 126
		}
		if boxproto.WriteFrame(client, typ, data) != nil || typ == boxproto.FrameExit || typ == boxproto.FrameError {
			// Non-exit payloads yield 126.
			return boxproto.ExitCode(data)
		}
	}
}
