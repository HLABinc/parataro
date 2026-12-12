// Package boxproto is the wire format shared by parataro-box (docker CLI shim in the
// gateway), boxd (guest manager) and box-agent (inside each unkernel guest).
// Spec: docs/box-design.md.
//
// Every connection carries exactly one request: a single JSON line (Request),
// answered by a single JSON line (Response). For OpExec, when Response.OK is true,
// both sides then switch to frames until a FrameExit (or FrameError) is sent.
// Closing the connection early means "kill it": the agent SIGKILLs the process group.
package boxproto

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Ops from parataro-box to boxd.
const (
	OpVersion      = "version"
	OpInfo         = "info"
	OpImageInspect = "image_inspect"
	OpRun          = "run"     // create + start a guest; Detach=false means run Cmd, wait, return its exit code (and remove if AutoRemove)
	OpExec         = "exec"    // also used boxd -> box-agent
	OpPs           = "ps"      // returns Containers matching Filters
	OpInspect      = "inspect" // returns Containers for IDs (by ID, ID prefix, or Name)
	OpStart        = "start"
	OpStop         = "stop"
	OpRm           = "rm"
	OpPing         = "ping" // boxd -> box-agent readiness probe
)

type Mount struct {
	Source      string // absolute path, same on gateway and boxd (shared volume)
	Destination string
	ReadOnly    bool
}

type RunSpec struct {
	Name       string
	Image      string
	Labels     map[string]string
	WorkingDir string
	Env        map[string]string // values already resolved by parataro-box
	User       string            // "" = root
	Cmd        []string          // Hermes sends ["sleep","infinity"]
	MemoryMiB  int64             // 0 = boxd default
	CPUs       float64
	Network    string // "none" or the one network boxd allows (BOXD_NETWORK, e.g. parataro-net)
	Mounts     []Mount
	Tmpfs      map[string]string // path -> options, e.g. "/tmp": "rw,nosuid,size=512m"
	ExtraHosts map[string]string // name -> ip (from --add-host; "host-gateway" resolved by boxd)
	Detach     bool
	AutoRemove bool
	// Stdin (with Detach=false): after Response{OK}, run switches to exec-style full-duplex frames.
	// Without Stdin, a non-detached run answers once with ExitCode/Stdout/Stderr.
	Stdin bool `json:",omitempty"`
	// Entrypoint: nil keeps the image default (ext4 images have none), "" clears, else one argv word prepended to Cmd.
	Entrypoint *string `json:",omitempty"`
	// Accepted docker hardening flags, recorded for inspect only (the guest VM is the boundary).
	CapAdd, CapDrop, SecurityOpt []string
	PidsLimit                    int64
	ShmSize                      string
}

type ExecSpec struct {
	Container  string // ID/prefix/name (parataro-box -> boxd only)
	Cmd        []string
	Env        map[string]string
	WorkingDir string
	User       string
	Stdin      bool // false: agent gives the process /dev/null and ignores FrameStdin
}

type Request struct {
	Op      string
	Run     *RunSpec  `json:",omitempty"`
	Exec    *ExecSpec `json:",omitempty"`
	IDs     []string  `json:",omitempty"` // inspect/start/stop/rm/image_inspect (image names)
	All     bool      `json:",omitempty"` // ps -a
	Filters []string  `json:",omitempty"` // ps --filter values, e.g. "label=hermes-agent=1", "status=exited"
	Force   bool      `json:",omitempty"` // rm -f
	Timeout int       `json:",omitempty"` // stop -t seconds
}

// Container mirrors the subset of `docker inspect` JSON that Hermes reads
// (field names match Docker so text/template formats work unchanged).
type Container struct {
	Id      string
	Name    string // with leading "/" like Docker
	Created string // RFC3339Nano
	Image   string
	State   struct {
		Status     string // created|running|exited
		Running    bool
		ExitCode   int
		StartedAt  string
		FinishedAt string // "0001-01-01T00:00:00Z" while running
	}
	Config struct {
		Image      string
		User       string
		Labels     map[string]string
		WorkingDir string
		Entrypoint []string
		Cmd        []string
	}
	HostConfig struct {
		NetworkMode string
		Privileged  bool
		CapAdd      []string
		CapDrop     []string
	}
	Mounts []struct {
		Type        string // "bind"
		Source      string
		Destination string
		RW          bool
	}
}

type Image struct {
	Id     string // "sha256:<hex>"
	Config struct{ Entrypoint []string }
}

type Response struct {
	OK         bool
	Error      string      `json:",omitempty"` // bare message (parataro-box adds "docker: Error response from daemon: "); NotFound for missing
	NotFound   bool        `json:",omitempty"`
	ID         string      `json:",omitempty"` // run
	ExitCode   int         `json:",omitempty"` // run without Detach
	Stdout     string      `json:",omitempty"` // run without Detach (small outputs only)
	Stderr     string      `json:",omitempty"`
	Containers []Container `json:",omitempty"`
	Images     []Image     `json:",omitempty"`
	Text       string      `json:",omitempty"` // version/info human text
	Info       *Info       `json:",omitempty"`
}

type Info struct {
	Driver          string   // "roomette" (so Hermes skips the overlay2 storage-opt probe)
	SecurityOptions []string // empty: no userns remap
}

// Frame types for OpExec streams.
const (
	FrameStdin      byte = 0
	FrameStdout     byte = 1
	FrameStderr     byte = 2
	FrameExit       byte = 3 // payload: 4-byte big-endian int32 exit code
	FrameStdinClose byte = 4 // empty payload
	FrameError      byte = 5 // payload: UTF-8 message; stream ends, client exits 126
)

const MaxFrame = 1 << 20

func WriteFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d", len(p))
	}
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(p)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(p)
	return err
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxFrame {
		return 0, nil, errors.New("frame too large")
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return h[0], p, err
}

func ExitPayload(code int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(code)))
	return b[:]
}

func ExitCode(p []byte) int {
	if len(p) != 4 {
		return 126
	}
	return int(int32(binary.BigEndian.Uint32(p)))
}

// WriteJSONLine / ReadJSONLine carry the Request and Response lines.
// Use one bufio.Reader per connection and keep reading frames from it afterwards.
func WriteJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func ReadJSONLine(r *bufio.Reader, v any) error {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(line, v)
}
