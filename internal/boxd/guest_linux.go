package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/virtiofs"
	"github.com/adrianliechti/roomette/vsock"
)

const agentPort = 1024

func RunGuest() error {
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0); err != nil {
		return err
	}
	var g guestConfig
	if err := json.NewDecoder(os.Stdin).Decode(&g); err != nil {
		return fmt.Errorf("read guest configuration: %w", err)
	}
	base, err := os.Open(g.ImagePath)
	if err != nil {
		return err
	}
	defer base.Close()
	fi, err := base.Stat()
	if err != nil {
		return err
	}
	delta, err := os.OpenFile(g.Delta, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer delta.Close()
	overlay, err := roomette.NewOverlay(delta, roomette.OverlayBase{Image: base, Size: fi.Size(), ID: g.ImageID}, fi.Size())
	if err != nil {
		return err
	}
	init, err := os.ReadFile(g.InitPath)
	if err != nil {
		return err
	}
	layout := struct {
		Mounts     []layoutMount     `json:"mounts,omitempty"`
		Tmpfs      map[string]string `json:"tmpfs,omitempty"`
		ExtraHosts map[string]string `json:"extraHosts,omitempty"`
	}{Tmpfs: g.Tmpfs, ExtraHosts: g.ExtraHosts}
	var shares []roomette.Share
	for _, m := range g.Mounts {
		share, closer, err := openShare(m)
		if err != nil {
			return fmt.Errorf("open mount %s: %w", m.Layout.Tag, err)
		}
		defer closer.Close()
		shares = append(shares, share)
		layout.Mounts = append(layout.Mounts, m.Layout)
	}
	data, err := json.Marshal(layout)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var network *roomette.Network
	if g.Network {
		network, err = roomette.NewNetwork(ctx)
		if err != nil {
			return err
		}
		defer network.Close()
	}
	sockets := vsock.New()
	defer sockets.Close()
	l, err := net.Listen("unix", g.Socket)
	if err != nil {
		return err
	}
	defer l.Close()
	go proxyAccept(ctx, l, sockets)
	// Discard guest console output by default; guest programs must not write to daemon logs.
	// BOXD_DEBUG_CONSOLE copies it to stderr for boot failures.
	var console io.Writer
	if os.Getenv("BOXD_DEBUG_CONSOLE") != "" {
		console = os.Stderr
	}
	err = roomette.Run(ctx, roomette.Config{
		Kernel: roomette.Bundle, Sockets: sockets, Network: network, Loopback: false, Console: console,
		Memory: g.MemoryMiB << 20, CPUs: g.CPUs, Shares: shares,
		Disks:     []roomette.Disk{{Overlay: overlay}},
		InitFiles: map[string][]byte{"init": init, "parataro-box.json": data},
	})
	if err != nil && console == nil {
		err = fmt.Errorf("%w (set BOXD_DEBUG_CONSOLE=1 for the guest console)", err)
	}
	return err
}

func openShare(m guestMount) (roomette.Share, io.Closer, error) {
	share := roomette.Share{Tag: m.Layout.Tag}
	root, err := os.OpenRoot(m.Root)
	if err != nil {
		return share, nil, err
	}
	defer root.Close()
	flags := syscall.O_RDONLY | syscall.O_NONBLOCK
	if !m.Layout.File {
		flags |= syscall.O_DIRECTORY
	}
	f, err := root.OpenFile(m.Relative, flags, 0)
	if err != nil {
		return share, nil, err
	}
	if !m.Layout.File {
		// Pin the validated directory when turning its fd into a virtiofs root.
		d, err := virtiofs.NewDir(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		if err != nil {
			f.Close()
			return share, nil, err
		}
		share.FS = virtiofs.ReadOnlyFS(d)
		return share, closePair{d, f}, nil
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return share, nil, fmt.Errorf("source is no longer a regular file")
	}
	share.FS = virtiofs.ReadOnlyFS(singleFile{file: f, FS: virtiofs.FromFS(nil)})
	return share, f, nil
}

// A regular-file share exposes exactly one pinned inode, not its parent directory.
type singleFile struct {
	virtiofs.FS
	file *os.File
}

func (f singleFile) Stat(name string) (virtiofs.Attr, error) {
	switch name {
	case ".":
		return virtiofs.Attr{Mode: virtiofs.ModeDir | 0555}, nil
	case "file":
		fi, err := f.file.Stat()
		if err != nil {
			return virtiofs.Attr{}, err
		}
		return virtiofs.Attr{Mode: virtiofs.ModeRegular | uint32(fi.Mode().Perm()&0555), Size: uint64(fi.Size()), Mtime: fi.ModTime()}, nil
	default:
		return virtiofs.Attr{}, os.ErrNotExist
	}
}
func (f singleFile) ReadDir(name string) ([]virtiofs.Entry, error) {
	if name != "." {
		return nil, os.ErrNotExist
	}
	return []virtiofs.Entry{{Name: "file", Mode: virtiofs.ModeRegular}}, nil
}
func (f singleFile) Readlink(string) (string, error) { return "", syscall.EINVAL }
func (f singleFile) StatFS() (virtiofs.StatFS, error) {
	return virtiofs.StatFS{BlockSize: 4096, NameLength: 255}, nil
}
func (f singleFile) Open(name string, _ virtiofs.OpenFlags) (virtiofs.File, error) {
	if name != "file" {
		return nil, os.ErrNotExist
	}
	return pinnedFile{f.file}, nil
}

type closePair struct{ first, second io.Closer }

func (c closePair) Close() error {
	defer c.second.Close()
	return c.first.Close()
}

type pinnedFile struct{ io.ReaderAt }

func (pinnedFile) Close() error                       { return nil }
func (pinnedFile) Sync() error                        { return nil }
func (pinnedFile) WriteAt([]byte, int64) (int, error) { return 0, virtiofs.EROFS }

func proxyAccept(ctx context.Context, listener net.Listener, sockets *vsock.Device) {
	for {
		c, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			dialCtx, cancel := context.WithTimeout(ctx, time.Second)
			a, err := sockets.Dial(dialCtx, agentPort)
			cancel()
			if err != nil {
				return
			}
			defer a.Close()
			go func() {
				defer a.Close()
				_, _ = io.Copy(a, c)
			}()
			_, _ = io.Copy(c, a)
		}()
	}
}
