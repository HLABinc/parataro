package boxd

import (
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HLABinc/parataro/internal/boxproto"
	"github.com/adrianliechti/roomette"
)

type config struct {
	socket, images, work, network string
	roots                         []string
	maxGuests                     int
	memoryMiB                     int64
	idle                          time.Duration
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func SocketPath() string { return env("BOXD_SOCKET", "/run/parataro-box/boxd.sock") }

func loadConfig() (config, error) {
	c := config{
		socket: SocketPath(), images: env("BOXD_IMAGES", "/opt/box/images"),
		work: env("BOXD_WORK", "/var/lib/boxd"), network: env("BOXD_NETWORK", "parataro-box"),
	}
	for _, root := range filepath.SplitList(os.Getenv("BOXD_MOUNT_ROOTS")) {
		if !filepath.IsAbs(root) {
			return c, fmt.Errorf("BOXD_MOUNT_ROOTS must contain absolute paths")
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			return c, err
		}
		fi, err := os.Stat(resolved)
		if err != nil || !fi.IsDir() || resolved == "/" {
			return c, fmt.Errorf("invalid mount root: %s", root)
		}
		c.roots = append(c.roots, resolved)
	}
	maxGuests, err := envInt("BOXD_MAX_GUESTS", "4", 1, math.MaxInt32)
	if err != nil {
		return c, err
	}
	c.maxGuests = int(maxGuests)
	c.memoryMiB, err = envInt("BOXD_MEMORY_MIB", "1024", roomette.MinMemory>>20, roomette.MaxMemory>>20)
	if err != nil {
		return c, err
	}
	seconds, err := envInt("BOXD_IDLE_SECONDS", "1800", 1, math.MaxInt64/int64(time.Second))
	c.idle = time.Duration(seconds) * time.Second
	return c, err
}

func envInt(key, fallback string, min, max int64) (int64, error) {
	v, err := strconv.ParseInt(env(key, fallback), 10, 64)
	if err != nil || v < min || v > max {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return v, nil
}

type cachedImage struct {
	Path, ID string
	once     sync.Once
	err      error
}

var (
	imageName   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]*$`)
	namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	hostPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
)

func (s *server) image(query string) (*cachedImage, error) {
	if imageName.MatchString(query) {
		if im := s.imageAt(filepath.Join(s.cfg.images, imageFile(query))); im.err == nil {
			return im, nil
		}
	}
	return s.imageByDigest(query)
}

func imageFile(name string) string {
	return strings.NewReplacer(":", "_", "/", "_").Replace(name) + ".ext4"
}

// imageAt caches the digest of the whole ext4; failures are not cached.
func (s *server) imageAt(file string) *cachedImage {
	entry, _ := s.images.LoadOrStore(file, &cachedImage{Path: file})
	im := entry.(*cachedImage)
	im.once.Do(func() {
		fi, err := os.Lstat(file)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			im.err = fmt.Errorf("No such image: %s", strings.TrimSuffix(filepath.Base(file), ".ext4"))
			return
		}
		f, err := os.Open(file)
		if err != nil {
			im.err = err
			return
		}
		defer f.Close()
		hash := sha256.New()
		if _, im.err = io.Copy(hash, f); im.err == nil {
			im.ID = fmt.Sprintf("sha256:%x", hash.Sum(nil))
		}
	})
	if im.err != nil {
		s.images.CompareAndDelete(file, im)
	}
	return im
}

// imageByDigest resolves "sha256:<hex>" or an unambiguous digest prefix.
func (s *server) imageByDigest(query string) (*cachedImage, error) {
	hex, _ := strings.CutPrefix(query, "sha256:")
	if hex == "" || len(hex) > 64 || strings.Trim(hex, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("invalid image name: %s", query)
	}
	entries, err := os.ReadDir(s.cfg.images)
	if err != nil {
		return nil, err
	}
	var match *cachedImage
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".ext4") {
			continue
		}
		im := s.imageAt(filepath.Join(s.cfg.images, e.Name()))
		if im.err != nil || !strings.HasPrefix(strings.TrimPrefix(im.ID, "sha256:"), hex) {
			continue
		}
		if match != nil && match.ID != im.ID {
			return nil, fmt.Errorf("ambiguous image digest prefix: %s", query)
		}
		match = im
	}
	if match == nil {
		return nil, fmt.Errorf("No such image: %s", query)
	}
	return match, nil
}

// command is the argv actually run: one entrypoint word is prepended to Cmd.
// ext4 images carry no entrypoint, so nil and "" both mean none.
func command(spec *boxproto.RunSpec) []string {
	if spec.Entrypoint == nil || *spec.Entrypoint == "" {
		return spec.Cmd
	}
	return append([]string{*spec.Entrypoint}, spec.Cmd...)
}

// guestConfig is sent only over the child's stdin. No command or env is needed for boot.
type guestConfig struct {
	ImagePath, ImageID, InitPath, Socket, Delta string
	MemoryMiB                                   int64
	CPUs                                        int
	Network                                     bool
	Mounts                                      []guestMount
	Tmpfs, ExtraHosts                           map[string]string
}

type guestMount struct {
	Root, Relative string // reopen relative to the allowed root, not to an unchecked absolute path
	Layout         layoutMount
}

type layoutMount struct {
	Tag         string `json:"tag"`
	Destination string `json:"destination"`
	File        bool   `json:"file,omitempty"`
	ReadOnly    bool   `json:"readOnly"`
}

func (s *server) validate(spec *boxproto.RunSpec) (guestConfig, error) {
	var g guestConfig
	if spec == nil || len(command(spec)) == 0 || command(spec)[0] == "" {
		return g, fmt.Errorf("run requires a command")
	}
	if spec.Entrypoint != nil && strings.ContainsRune(*spec.Entrypoint, 0) {
		return g, fmt.Errorf("invalid entrypoint")
	}
	if spec.Name != "" && !namePattern.MatchString(spec.Name) {
		return g, fmt.Errorf("invalid container name: %s", spec.Name)
	}
	if spec.Network != "none" && spec.Network != s.cfg.network {
		return g, fmt.Errorf("network must be none or %s", s.cfg.network)
	}
	if math.IsNaN(spec.CPUs) || spec.CPUs < 0 || spec.CPUs > roomette.MaxCPUs {
		return g, fmt.Errorf("CPUs must be between 0 and %d", roomette.MaxCPUs)
	}
	memory := spec.MemoryMiB
	if memory == 0 {
		memory = s.cfg.memoryMiB
	}
	// Hermes probes cgroup support with --memory 64m; the VM is the boundary, so raise small values.
	memory = max(memory, roomette.MinMemory>>20)
	if memory > roomette.MaxMemory>>20 {
		return g, fmt.Errorf("memory must be at most %d MiB", roomette.MaxMemory>>20)
	}
	used := make(map[string]bool)
	addTarget := func(p string) error {
		if !path.IsAbs(p) || path.Clean(p) != p || p == "/" || strings.ContainsRune(p, 0) || used[p] {
			return fmt.Errorf("invalid or duplicate mount destination: %s", p)
		}
		used[p] = true
		return nil
	}
	for _, m := range spec.Mounts {
		if !m.ReadOnly {
			return g, fmt.Errorf("bind mounts must be read-only")
		}
		if err := addTarget(m.Destination); err != nil {
			return g, err
		}
		if !filepath.IsAbs(m.Source) {
			return g, fmt.Errorf("bind source must be absolute: %s", m.Source)
		}
		src, err := filepath.EvalSymlinks(m.Source)
		if err != nil {
			return g, err
		}
		var match guestMount
		for _, allowed := range s.cfg.roots {
			if rel, err := filepath.Rel(allowed, src); err == nil && filepath.IsLocal(rel) {
				match.Root, match.Relative = allowed, rel
				break
			}
		}
		if match.Root == "" {
			return g, fmt.Errorf("bind source is outside BOXD_MOUNT_ROOTS: %s", m.Source)
		}
		fi, err := os.Stat(src)
		if err != nil || !(fi.IsDir() || fi.Mode().IsRegular()) {
			return g, fmt.Errorf("bind source must be an existing directory or regular file: %s", m.Source)
		}
		match.Layout = layoutMount{Tag: fmt.Sprintf("share%d", len(g.Mounts)), Destination: m.Destination, File: !fi.IsDir(), ReadOnly: true}
		g.Mounts = append(g.Mounts, match)
	}
	for p := range spec.Tmpfs {
		if err := addTarget(p); err != nil {
			return g, err
		}
	}
	g.ExtraHosts = make(map[string]string, len(spec.ExtraHosts))
	for host, value := range spec.ExtraHosts {
		if !hostPattern.MatchString(host) {
			return g, fmt.Errorf("invalid --add-host hostname")
		}
		if value == "host-gateway" {
			var err error
			value, err = defaultGateway()
			if err != nil {
				return g, err
			}
		}
		ip, err := netip.ParseAddr(value)
		if err != nil || ip.Zone() != "" {
			return g, fmt.Errorf("invalid --add-host address for %s", host)
		}
		g.ExtraHosts[host] = ip.String()
	}
	im, err := s.image(spec.Image)
	if err != nil {
		return g, err
	}
	g.ImagePath, g.ImageID = im.Path, im.ID
	g.InitPath = filepath.Join(s.cfg.images, "parataro-box-init")
	g.CPUs, g.MemoryMiB = max(1, int(math.Ceil(spec.CPUs))), memory
	g.Network, g.Tmpfs = spec.Network != "none", spec.Tmpfs
	return g, nil
}

func defaultGateway() (string, error) {
	b, err := os.ReadFile("/proc/net/route")
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 8 && f[1] == "00000000" && f[7] == "00000000" && f[2] != "00000000" {
				if n, err := strconv.ParseUint(f[2], 16, 32); err == nil {
					return netip.AddrFrom4([4]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}).String(), nil
				}
			}
		}
	}
	return "", fmt.Errorf("cannot resolve host-gateway: no IPv4 default gateway")
}
