package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const bootConfig = "/run/kw-lower/parataro-box.json"

type guestConfig struct {
	Mounts     []guestMount      `json:"mounts"`
	Tmpfs      map[string]string `json:"tmpfs"`
	ExtraHosts map[string]string `json:"extraHosts"`
}

type guestMount struct {
	Tag         string `json:"tag"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"readOnly"`
	File        bool   `json:"file"`
}

func setupGuest() error {
	var cfg guestConfig
	data, err := os.ReadFile(bootConfig)
	if err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("guest config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return cfg.apply()
}

func (cfg guestConfig) apply() error {
	type mount struct {
		path string
		do   func() error
	}
	mounts := make([]mount, 0, len(cfg.Mounts)+len(cfg.Tmpfs)+1)
	for _, m := range cfg.Mounts {
		mounts = append(mounts, mount{m.Destination, m.attach})
	}
	if _, ok := cfg.Tmpfs["/tmp"]; !ok {
		mounts = append(mounts, mount{"/tmp", func() error {
			return unix.Mount("tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777")
		}})
	}
	for path, options := range cfg.Tmpfs {
		mounts = append(mounts, mount{path, func() error {
			if err := os.MkdirAll(path, 0755); err != nil {
				return err
			}
			if options == "" {
				options = "defaults"
			}
			if out, err := exec.Command("/usr/bin/mount", "-t", "tmpfs", "-o", options, "--", "tmpfs", path).CombinedOutput(); err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}})
	}
	// A parent path sorts before all children; apply both mount families together.
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].path < mounts[j].path })
	for i, m := range mounts {
		if !filepath.IsAbs(m.path) || filepath.Clean(m.path) != m.path || m.path == "/" {
			return fmt.Errorf("invalid mount destination %q", m.path)
		}
		if i > 0 && m.path == mounts[i-1].path {
			return fmt.Errorf("duplicate mount destination %q", m.path)
		}
	}
	if err := addHosts(cfg.ExtraHosts); err != nil {
		return err
	}
	for _, m := range mounts {
		if err := m.do(); err != nil {
			return fmt.Errorf("mount %q: %w", m.path, err)
		}
	}
	return nil
}

func (m guestMount) attach() error {
	if m.Tag == "" || strings.ContainsAny(m.Tag, "/\x00") {
		return fmt.Errorf("invalid share tag %q", m.Tag)
	}
	flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
	if m.ReadOnly || m.File {
		flags |= unix.MS_RDONLY
	}
	if !m.File {
		if err := os.MkdirAll(m.Destination, 0755); err != nil {
			return err
		}
		return unix.Mount(m.Tag, m.Destination, "virtiofs", flags, "")
	}
	stage, err := os.MkdirTemp("/run", "box-share-")
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if err := unix.Mount(m.Tag, stage, "virtiofs", flags, ""); err != nil {
		return err
	}
	defer unix.Unmount(stage, unix.MNT_DETACH)
	if err := os.MkdirAll(filepath.Dir(m.Destination), 0755); err != nil {
		return err
	}
	if _, err := os.Lstat(m.Destination); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(m.Destination, os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return unix.Mount(filepath.Join(stage, "file"), m.Destination, "", unix.MS_BIND, "")
}

func addHosts(hosts map[string]string) error {
	if len(hosts) == 0 {
		return nil
	}
	var entries strings.Builder
	entries.WriteByte('\n')
	for name, addr := range hosts {
		if _, err := netip.ParseAddr(addr); err != nil {
			return fmt.Errorf("invalid extra host IP %q: %w", addr, err)
		}
		if name == "" || strings.ContainsAny(name, " \t\r\n#\x00") {
			return fmt.Errorf("invalid extra host name %q", name)
		}
		fmt.Fprintf(&entries, "%s\t%s\n", addr, name)
	}
	f, err := os.OpenFile("/etc/hosts", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(entries.String())
	return errors.Join(err, f.Close())
}
