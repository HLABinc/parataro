package boxd

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
	"github.com/adrianliechti/roomette"
)

func testServer(t *testing.T) (*server, boxproto.RunSpec, string, *fakeLauncher) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "home")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "test_sandbox_1.ext4"), []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	l := &fakeLauncher{}
	s := newServer(config{images: base, roots: []string{root}, memoryMiB: 1024, network: "parataro-box", maxGuests: 2, idle: time.Minute}, l, time.Now)
	t.Cleanup(s.shutdown)
	return s, boxproto.RunSpec{Image: "test/sandbox:1", Cmd: []string{"sleep", "infinity"}, Network: "none", Detach: true}, root, l
}

func TestValidationAndImages(t *testing.T) {
	s, spec, root, _ := testServer(t)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	outside := root + "-outside"
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		edit func(*boxproto.RunSpec)
	}{
		{"image", func(r *boxproto.RunSpec) { r.Image = "not-built:1" }},
		{"network", func(r *boxproto.RunSpec) { r.Network = "host" }},
		{"cpu", func(r *boxproto.RunSpec) { r.CPUs = -1 }},
		{"memory", func(r *boxproto.RunSpec) { r.MemoryMiB = roomette.MaxMemory>>20 + 1 }}, // small values are raised, too large is refused
		{"relative", func(r *boxproto.RunSpec) { r.Mounts[0].Source = "home" }},
		{"missing", func(r *boxproto.RunSpec) { r.Mounts[0].Source = filepath.Join(root, "missing") }},
		{"prefix", func(r *boxproto.RunSpec) { r.Mounts[0].Source = outside }},
		{"symlink escape", func(r *boxproto.RunSpec) { r.Mounts[0].Source = link }},
		{"writable", func(r *boxproto.RunSpec) { r.Mounts[0].ReadOnly = false }},
		{"guest root", func(r *boxproto.RunSpec) { r.Mounts[0].Destination = "/" }},
		{"duplicate target", func(r *boxproto.RunSpec) { r.Tmpfs = map[string]string{"/file": ""} }},
		{"hosts injection", func(r *boxproto.RunSpec) { r.ExtraHosts = map[string]string{"foo\nbar": "1.2.3.4"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := spec
			r.Mounts = []boxproto.Mount{{Source: file, Destination: "/file", ReadOnly: true}}
			tt.edit(&r)
			if _, err := s.validate(&r); err == nil {
				t.Fatal("validation succeeded")
			}
		})
	}
	spec.CPUs, spec.Network = 1.01, "parataro-box"
	spec.Mounts = []boxproto.Mount{{Source: file, Destination: "/file", ReadOnly: true}, {Source: root, Destination: "/dir", ReadOnly: true}}
	spec.ExtraHosts = map[string]string{"example": "2001:db8::1"}
	g, err := s.validate(&spec)
	if err != nil || g.CPUs != 2 || g.MemoryMiB != 1024 || !g.Network || !g.Mounts[0].Layout.File || g.Mounts[1].Layout.File {
		t.Fatalf("validate: %+v, %v", g, err)
	}
	want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("disk")))
	if g.ImageID != want {
		t.Fatalf("image ID: got %s, want %s", g.ImageID, want)
	}
	if err := os.Remove(g.ImagePath); err != nil {
		t.Fatal(err)
	}
	if im, err := s.image(spec.Image); err != nil || im.ID != want {
		t.Fatalf("image cache: %+v, %v", im, err)
	}
}

func TestFiltersAndResolution(t *testing.T) {
	s, spec, _, _ := testServer(t)
	spec.Name, spec.Labels = "hello-world", map[string]string{"hermes": "1", "key": ""}
	r := newRecord(&spec, "hash", time.Now())
	r.container.Id, r.container.State.Status, r.container.State.Running = "aa1122", "running", true
	spec.Name = "next"
	other := newRecord(&spec, "hash", time.Now())
	other.container.Id, other.container.State.Status = "aa3344", "exited"
	s.records[r.container.Id], s.records[other.container.Id] = r, other
	for _, name := range []string{"hello-world", "/hello-world", "aa1122", "aa11"} {
		if found, resp := s.resolve(name); found != r || !resp.OK {
			t.Fatalf("resolve %s: %+v", name, resp)
		}
	}
	if _, resp := s.resolve("aa"); resp.OK || resp.NotFound {
		t.Fatalf("ambiguous lookup: %+v", resp)
	}
	if _, resp := s.resolve("none"); !resp.NotFound {
		t.Fatalf("missing lookup: %+v", resp)
	}
	for _, tt := range []struct {
		filters []string
		all     bool
		want    int
	}{
		{nil, false, 1}, {nil, true, 2},
		{[]string{"label=hermes=1", "label=key", "name=world", "id=aa"}, true, 1},
		{[]string{"status=exited"}, false, 0}, {[]string{"status=exited"}, true, 1},
		{[]string{"status=running", "status=exited", "label=hermes=1"}, true, 2},
		{[]string{"label=hermes=2", "label=key"}, true, 0},
	} {
		res := s.request(boxproto.Request{Op: boxproto.OpPs, All: tt.all, Filters: tt.filters})
		if !res.OK || len(res.Containers) != tt.want {
			t.Fatalf("filter %v (all=%v): %+v", tt.filters, tt.all, res)
		}
	}
}

func TestLifecycleAndIdle(t *testing.T) {
	s, spec, _, l := testServer(t)
	var elapsed time.Duration
	stamp := time.Now()
	s.now = func() time.Time { return stamp.Add(elapsed) }
	s.cfg.maxGuests = 1
	spec.Name = "main"
	res := s.run(t.Context(), &spec, nil, nil)
	if !res.OK || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(res.ID) {
		t.Fatalf("run: %+v", res)
	}
	query := func(op string, force bool) boxproto.Response {
		return s.request(boxproto.Request{Op: op, IDs: []string{res.ID[:12]}, Force: force})
	}
	if out := s.run(t.Context(), &spec, nil, nil); out.OK || !strings.Contains(out.Error, "name already in use") {
		t.Fatalf("duplicate name: %+v", out)
	}
	spec.Name = "overflow"
	if out := s.run(t.Context(), &spec, nil, nil); out.OK || !strings.Contains(out.Error, "maximum concurrent") {
		t.Fatalf("guest limit: %+v", out)
	}
	if !query(boxproto.OpStart, false).OK || query(boxproto.OpRm, false).OK {
		t.Fatal("unexpected start or rm")
	}
	elapsed = 59 * time.Second
	s.reap()
	if !query(boxproto.OpInspect, false).Containers[0].State.Running {
		t.Fatal("reaped too soon")
	}
	if out := query(boxproto.OpStop, false); !out.OK {
		t.Fatalf("stop: %+v", out)
	}
	state := query(boxproto.OpInspect, false).Containers[0].State
	if state.Running || state.Status != "exited" || state.ExitCode != 137 || state.FinishedAt == zeroTime {
		t.Fatalf("stopped state: %+v", state)
	}
	if query(boxproto.OpStart, false).OK || !query(boxproto.OpRm, false).OK {
		t.Fatal("unexpected start or rm of exited guest")
	}
	res = s.run(t.Context(), &spec, nil, nil)
	if !res.OK {
		t.Fatalf("second run: %+v", res)
	}
	s.mu.Lock()
	r := s.records[res.ID]
	r.active++
	s.mu.Unlock()
	elapsed += time.Minute
	s.reap()
	select {
	case <-l.last.Done():
		t.Fatal("reaped active exec")
	default:
	}
	s.mu.Lock()
	r.active--
	s.mu.Unlock()
	s.reap()
	select {
	case <-r.done:
	case <-time.After(time.Second):
		t.Fatal("idle guest was not reaped")
	}
	if !query(boxproto.OpInspect, false).NotFound {
		t.Fatal("idle guest still exists")
	}
}

func TestInteractiveRun(t *testing.T) {
	s, spec, _, _ := testServer(t)
	spec.Detach, spec.AutoRemove, spec.Stdin, spec.Cmd = false, true, true, []string{"cat"}
	c, server := net.Pipe()
	defer c.Close()
	go s.serveConn(t.Context(), server)
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if err := boxproto.WriteJSONLine(c, boxproto.Request{Op: boxproto.OpRun, Run: &spec}); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	var ack boxproto.Response
	if err := boxproto.ReadJSONLine(reader, &ack); err != nil || !ack.OK || ack.ID == "" {
		t.Fatalf("run handshake: %+v, %v", ack, err)
	}
	if err := boxproto.WriteFrame(c, boxproto.FrameStdin, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if typ, p, err := boxproto.ReadFrame(reader); err != nil || typ != boxproto.FrameStdout || string(p) != "hello" {
		t.Fatalf("echoed frame: %d, %q, %v", typ, p, err)
	}
	if err := boxproto.WriteFrame(c, boxproto.FrameStdinClose, nil); err != nil {
		t.Fatal(err)
	}
	if typ, p, err := boxproto.ReadFrame(reader); err != nil || typ != boxproto.FrameExit || boxproto.ExitCode(p) != 0 {
		t.Fatalf("exit frame: %d, %d, %v", typ, boxproto.ExitCode(p), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for s.request(boxproto.Request{Op: boxproto.OpInspect, IDs: []string{ack.ID}}).NotFound == false {
		if time.Now().After(deadline) {
			t.Fatal("--rm interactive run was retained")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEntrypointAndDigest(t *testing.T) {
	s, spec, _, l := testServer(t)
	word := "sh"
	spec.Entrypoint, spec.Cmd = &word, []string{"sleep", "infinity"}
	res := s.run(t.Context(), &spec, nil, nil)
	if !res.OK {
		t.Fatalf("run with entrypoint: %+v", res)
	}
	if got := l.last.lastExec().Exec.Cmd; strings.Join(got, " ") != "sh sleep infinity" {
		t.Fatalf("entrypoint argv: %q", got)
	}
	state := s.request(boxproto.Request{Op: boxproto.OpInspect, IDs: []string{res.ID}}).Containers[0]
	if strings.Join(state.Config.Entrypoint, " ") != "sh" || strings.Join(state.Config.Cmd, " ") != "sleep infinity" {
		t.Fatalf("recorded entrypoint: %+v", state.Config)
	}
	empty := ""
	spec.Entrypoint, spec.Name = &empty, "cleared"
	if res := s.run(t.Context(), &spec, nil, nil); !res.OK {
		t.Fatalf("run with cleared entrypoint: %+v", res)
	}
	if got := l.last.lastExec().Exec.Cmd; strings.Join(got, " ") != "sleep infinity" {
		t.Fatalf("cleared entrypoint argv: %q", got)
	}
	im, err := s.image("test/sandbox:1")
	if err != nil {
		t.Fatal(err)
	}
	hex := strings.TrimPrefix(im.ID, "sha256:")
	for _, query := range []string{im.ID, "sha256:" + hex[:12], hex[:12]} {
		found, err := s.image(query)
		if err != nil || found.Path != im.Path {
			t.Fatalf("digest lookup %s: %+v, %v", query, found, err)
		}
		out := s.request(boxproto.Request{Op: boxproto.OpImageInspect, IDs: []string{query}})
		if !out.OK || len(out.Images) != 1 || out.Images[0].Id != im.ID {
			t.Fatalf("image inspect %s: %+v", query, out)
		}
	}
	for _, query := range []string{"sha256:", "sha256:zz", "sha256:" + strings.Repeat("0", 64), "missing:1"} {
		if _, err := s.image(query); err == nil {
			t.Fatalf("digest lookup %s succeeded", query)
		}
	}
}

func TestExecOnStoppedContainer(t *testing.T) {
	s, spec, _, _ := testServer(t)
	res := s.run(t.Context(), &spec, nil, nil)
	if !res.OK {
		t.Fatalf("run: %+v", res)
	}
	if out := s.request(boxproto.Request{Op: boxproto.OpStop, IDs: []string{res.ID}}); !out.OK {
		t.Fatalf("stop: %+v", out)
	}
	c, server := net.Pipe()
	defer c.Close()
	go s.serveConn(t.Context(), server)
	c.SetDeadline(time.Now().Add(2 * time.Second))
	req := boxproto.Request{Op: boxproto.OpExec, Exec: &boxproto.ExecSpec{Container: res.ID, Cmd: []string{"echo"}}}
	if err := boxproto.WriteJSONLine(c, req); err != nil {
		t.Fatal(err)
	}
	var out boxproto.Response
	if err := boxproto.ReadJSONLine(bufio.NewReader(c), &out); err != nil {
		t.Fatal(err)
	}
	// dockercli adds the "docker: Error response from daemon: " prefix itself.
	want := "container " + res.ID + " is not running"
	if out.OK || out.NotFound || out.Error != want {
		t.Fatalf("exec on stopped container: %+v, want %q", out, want)
	}
}

func TestForegroundAndExec(t *testing.T) {
	s, spec, _, l := testServer(t)
	spec.Detach, spec.AutoRemove, spec.Cmd = false, true, []string{"probe"}
	out := s.run(t.Context(), &spec, nil, nil)
	if !out.OK || out.ExitCode != 4 || out.Stdout != "stdout" || out.Stderr != "stderr" {
		t.Fatalf("foreground run: %+v", out)
	}
	if !s.request(boxproto.Request{Op: boxproto.OpInspect, IDs: []string{out.ID}}).NotFound {
		t.Fatal("--rm probe was retained")
	}
	spec.Detach, spec.AutoRemove, spec.Cmd = true, false, []string{"sleep", "infinity"}
	out = s.run(t.Context(), &spec, nil, nil)
	if !out.OK {
		t.Fatalf("detached run: %+v", out)
	}
	g := l.last
	c, server := net.Pipe()
	defer c.Close()
	go s.serveConn(t.Context(), server)
	c.SetDeadline(time.Now().Add(time.Second))
	req := boxproto.Request{Op: boxproto.OpExec, Exec: &boxproto.ExecSpec{Container: out.ID, Cmd: []string{"echo"}, Stdin: true}}
	if err := boxproto.WriteJSONLine(c, req); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	var ack boxproto.Response
	if err := boxproto.ReadJSONLine(reader, &ack); err != nil || !ack.OK {
		t.Fatalf("exec handshake: %+v, %v", ack, err)
	}
	if err := boxproto.WriteFrame(c, boxproto.FrameStdin, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if typ, p, err := boxproto.ReadFrame(reader); err != nil || typ != boxproto.FrameStdout || string(p) != "payload" {
		t.Fatalf("echo frame: %d, %q, %v", typ, p, err)
	}
	g.Kill()
	if typ, _, err := boxproto.ReadFrame(reader); err != nil || typ != boxproto.FrameError {
		t.Fatalf("guest disconnect frame: %d, %v", typ, err)
	}
}

type fakeLauncher struct{ last *fakeGuest }

func (l *fakeLauncher) Start(_ string, _ guestConfig) (guest, error) {
	l.last = &fakeGuest{done: make(chan struct{})}
	return l.last, nil
}

type fakeGuest struct {
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	reqs []boxproto.Request
}

func (g *fakeGuest) lastExec() boxproto.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.reqs) == 0 {
		return boxproto.Request{}
	}
	return g.reqs[len(g.reqs)-1]
}

func (g *fakeGuest) Done() <-chan struct{} { return g.done }
func (g *fakeGuest) ExitCode() int         { return 137 }
func (g *fakeGuest) Kill() error {
	g.once.Do(func() { close(g.done) })
	return nil
}

func (g *fakeGuest) Dial(_ context.Context) (net.Conn, error) {
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			select {
			case <-g.Done():
				b.Close()
			case <-finished:
			}
		}()
		r := bufio.NewReader(b)
		var req boxproto.Request
		if boxproto.ReadJSONLine(r, &req) != nil {
			return
		}
		if req.Op != boxproto.OpPing {
			// Record before answering: the caller checks lastExec as soon as it sees OK.
			g.mu.Lock()
			g.reqs = append(g.reqs, req)
			g.mu.Unlock()
		}
		if boxproto.WriteJSONLine(b, boxproto.Response{OK: true}) != nil {
			return
		}
		if req.Op == boxproto.OpPing {
			return
		}
		switch req.Exec.Cmd[0] {
		case "probe":
			_ = boxproto.WriteFrame(b, boxproto.FrameStdout, []byte("stdout"))
			_ = boxproto.WriteFrame(b, boxproto.FrameStderr, []byte("stderr"))
			_ = boxproto.WriteFrame(b, boxproto.FrameExit, boxproto.ExitPayload(4))
		case "cat":
			for {
				typ, p, err := boxproto.ReadFrame(r)
				if err != nil {
					return
				}
				if typ == boxproto.FrameStdinClose {
					_ = boxproto.WriteFrame(b, boxproto.FrameExit, boxproto.ExitPayload(0))
					return
				}
				_ = boxproto.WriteFrame(b, boxproto.FrameStdout, p)
			}
		case "echo":
			if typ, p, err := boxproto.ReadFrame(r); err == nil && typ == boxproto.FrameStdin {
				_ = boxproto.WriteFrame(b, boxproto.FrameStdout, p)
			}
			fallthrough
		default:
			_, _ = r.ReadByte()
		}
	}()
	return a, nil
}
