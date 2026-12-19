package boxd

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
)

const zeroTime = "0001-01-01T00:00:00Z"

type launcher interface {
	Start(id string, cfg guestConfig) (guest, error)
}

type guest interface {
	Dial(context.Context) (net.Conn, error)
	Done() <-chan struct{}
	ExitCode() int // valid after Done closes
	Kill() error
}

type record struct {
	container boxproto.Container
	guest     guest
	done      chan struct{}
	last      time.Time
	active    int
	auto      bool
	ending    bool
	remove    bool
	code      *int
}

type server struct {
	cfg      config
	launcher launcher
	now      func() time.Time
	mu       sync.Mutex
	records  map[string]*record
	images   sync.Map
}

func newServer(cfg config, l launcher, now func() time.Time) *server {
	return &server{cfg: cfg, launcher: l, now: now, records: make(map[string]*record)}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func newRecord(spec *boxproto.RunSpec, imageID string, now time.Time) *record {
	id := fmt.Sprintf("%x", randBytes())
	name := spec.Name
	if name == "" {
		name = id[:12]
	}
	c := boxproto.Container{Id: id, Name: "/" + name, Created: stamp(now), Image: imageID}
	c.Config.Image, c.Config.User, c.Config.Labels = spec.Image, spec.User, spec.Labels
	c.Config.WorkingDir, c.Config.Cmd = spec.WorkingDir, spec.Cmd
	if ep := spec.Entrypoint; ep != nil && *ep != "" {
		c.Config.Entrypoint = []string{*ep}
	}
	c.HostConfig.NetworkMode, c.HostConfig.CapAdd, c.HostConfig.CapDrop = spec.Network, spec.CapAdd, spec.CapDrop
	c.State.Status, c.State.StartedAt, c.State.FinishedAt = "created", zeroTime, zeroTime
	for _, m := range spec.Mounts {
		c.Mounts = append(c.Mounts, struct {
			Type, Source, Destination string
			RW                        bool
		}{"bind", m.Source, m.Destination, false})
	}
	r := &record{container: c, done: make(chan struct{}), last: now, auto: spec.AutoRemove}
	return r
}

func randBytes() [32]byte {
	var id [32]byte
	rand.Read(id[:])
	return id
}

// Exact IDs and names take precedence over ID prefixes.
func (s *server) resolve(query string) (*record, boxproto.Response) {
	if r := s.records[query]; r != nil {
		return r, boxproto.Response{OK: true}
	}
	name := "/" + strings.TrimPrefix(query, "/")
	var prefix *record
	count := 0
	for id, r := range s.records {
		if r.container.Name == name {
			return r, boxproto.Response{OK: true}
		}
		if query != "" && strings.HasPrefix(id, query) {
			prefix, count = r, count+1
		}
	}
	switch count {
	case 0:
		return nil, boxproto.Response{NotFound: true, Error: "No such container: " + query}
	case 1:
		return prefix, boxproto.Response{OK: true}
	default:
		return nil, failure(fmt.Errorf("ambiguous container ID prefix: %s", query))
	}
}

func failure(err error) boxproto.Response { return boxproto.Response{Error: err.Error()} }

func (s *server) boot(ctx context.Context, spec *boxproto.RunSpec, cfg guestConfig) (*record, guest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	r := newRecord(spec, cfg.ImageID, s.now())
	n := 0
	for _, other := range s.records {
		if other.container.Name == r.container.Name {
			return nil, nil, fmt.Errorf("container name already in use: %s", r.container.Name)
		}
		if other.guest != nil {
			n++
		}
	}
	if n >= s.cfg.maxGuests {
		return nil, nil, fmt.Errorf("maximum concurrent guests reached (%d)", s.cfg.maxGuests)
	}
	g, err := s.launcher.Start(r.container.Id, cfg)
	if err != nil {
		return nil, nil, err
	}
	r.guest = g
	s.records[r.container.Id] = r
	go s.watch(r, g)
	return r, g, nil
}

func (s *server) watch(r *record, g guest) {
	<-g.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := &r.container.State
	state.Status, state.Running, state.FinishedAt = "exited", false, stamp(s.now())
	state.ExitCode = g.ExitCode()
	if r.code != nil {
		state.ExitCode = *r.code
	}
	r.guest = nil
	if r.remove || (r.auto && !r.ending) {
		delete(s.records, r.container.Id)
	}
	slog.Info("guest exited", "id", r.container.Id, "code", state.ExitCode)
	close(r.done)
}

// endLocked accepts an optional command exit code; otherwise the process exit is used.
func (s *server) endLocked(r *record, remove bool, code *int) error {
	if r.guest == nil {
		if remove {
			delete(s.records, r.container.Id)
		}
		return nil
	}
	if !r.ending {
		if err := r.guest.Kill(); err != nil {
			return err
		}
		r.ending, r.code = true, code
	}
	r.remove = r.remove || remove
	return nil
}

func (s *server) finish(r *record, remove bool, code *int) error {
	s.mu.Lock()
	err := s.endLocked(r, remove, code)
	s.mu.Unlock()
	if err == nil {
		<-r.done
	}
	return err
}

func (s *server) reap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, r := range s.records {
		if r.container.State.Running && !r.ending && r.active == 0 && now.Sub(r.last) >= s.cfg.idle {
			if err := s.endLocked(r, true, nil); err != nil {
				slog.Error("reap guest", "id", r.container.Id, "error", err)
			}
		}
	}
}

func (s *server) shutdown() {
	s.mu.Lock()
	var pending []<-chan struct{}
	for _, r := range s.records {
		if r.guest != nil {
			if err := s.endLocked(r, true, nil); err == nil {
				pending = append(pending, r.done)
			} else {
				slog.Error("kill guest", "id", r.container.Id, "error", err)
			}
		}
	}
	s.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

func psFilters(filters []string) (func(boxproto.Container) bool, error) {
	groups := make(map[string][]string)
	for _, f := range filters {
		k, v, ok := strings.Cut(f, "=")
		switch k {
		case "label", "status", "name", "id":
		default:
			ok = false
		}
		if !ok || v == "" || (k == "label" && strings.HasPrefix(v, "=")) {
			return nil, fmt.Errorf("invalid ps filter: %s", f)
		}
		groups[k] = append(groups[k], v)
	}
	return func(c boxproto.Container) bool {
		for k, values := range groups {
			match := false
			for _, v := range values {
				switch k {
				case "label":
					key, want, hasValue := strings.Cut(v, "=")
					got, exists := c.Config.Labels[key]
					// Docker requires every label filter to match.
					if !exists || (hasValue && got != want) {
						return false
					}
					match = true
				case "status":
					match = match || c.State.Status == v
				case "name":
					match = match || strings.Contains(c.Name, v)
				case "id":
					match = match || strings.HasPrefix(c.Id, v)
				}
			}
			if !match {
				return false
			}
		}
		return true
	}, nil
}

func (s *server) request(req boxproto.Request) boxproto.Response {
	out := boxproto.Response{OK: true}
	switch req.Op {
	case boxproto.OpVersion:
		out.Text = "parataro-box (roomette v0.2.4)"
	case boxproto.OpInfo:
		out.Info, out.Text = &boxproto.Info{Driver: "roomette", SecurityOptions: []string{}}, "Storage Driver: roomette"
	case boxproto.OpImageInspect:
		for _, name := range req.IDs {
			im, err := s.image(name)
			if err != nil {
				return failure(err)
			}
			out.Images = append(out.Images, boxproto.Image{Id: im.ID})
		}
	case boxproto.OpPs:
		match, err := psFilters(req.Filters)
		if err != nil {
			return failure(err)
		}
		s.mu.Lock()
		for _, r := range s.records {
			if (req.All || r.container.State.Running) && match(r.container) {
				out.Containers = append(out.Containers, r.container)
			}
		}
		s.mu.Unlock()
		slices.SortFunc(out.Containers, func(a, b boxproto.Container) int { return strings.Compare(b.Created, a.Created) })
	case boxproto.OpInspect, boxproto.OpStart, boxproto.OpStop, boxproto.OpRm:
		for _, query := range req.IDs {
			s.mu.Lock()
			r, resp := s.resolve(query)
			var wait <-chan struct{}
			if resp.OK {
				switch req.Op {
				case boxproto.OpInspect:
					out.Containers = append(out.Containers, r.container)
				case boxproto.OpStart:
					if r.ending || !r.container.State.Running {
						// Guests are throwaway; Hermes reads this string and creates a fresh container.
						resp = failure(fmt.Errorf("container %s is not running", r.container.Id))
					}
				case boxproto.OpStop, boxproto.OpRm:
					remove := req.Op == boxproto.OpRm
					if remove && !req.Force && r.guest != nil {
						resp = failure(fmt.Errorf("cannot remove running container: %s", query))
					} else if err := s.endLocked(r, remove, nil); err != nil {
						resp = failure(err)
					} else {
						wait = r.done
					}
				}
			}
			s.mu.Unlock()
			if !resp.OK {
				return resp
			}
			if wait != nil {
				<-wait
			}
		}
	default:
		return failure(fmt.Errorf("unknown boxd operation"))
	}
	return out
}

func (s *server) serveConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	reader := bufio.NewReaderSize(c, boxproto.MaxFrame)
	var req boxproto.Request
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	// Limit the request line without reading away any following stdin frames.
	line, err := reader.ReadSlice('\n')
	_ = c.SetReadDeadline(time.Time{})
	if err != nil || json.Unmarshal(line, &req) != nil {
		_ = boxproto.WriteJSONLine(c, failure(fmt.Errorf("invalid or oversized request")))
		return
	}
	switch req.Op {
	case boxproto.OpExec:
		s.exec(ctx, c, reader, req)
	case boxproto.OpRun:
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if req.Run == nil {
			_ = boxproto.WriteJSONLine(c, failure(fmt.Errorf("run requires a spec")))
			return
		}
		if req.Run.Detach || !req.Run.Stdin {
			go discardUntilClosed(reader, cancel)
		}
		res := s.run(ctx, req.Run, c, reader)
		// A streaming run answers and then sends frames from inside run.
		if req.Run.Detach || !req.Run.Stdin {
			_ = boxproto.WriteJSONLine(c, res)
		}
	default:
		_ = boxproto.WriteJSONLine(c, s.request(req))
	}
}

func discardUntilClosed(r io.Reader, cancel context.CancelFunc) {
	_, _ = io.Copy(io.Discard, r)
	cancel()
}
