package main

import (
	"errors"
	"log"
	"os"

	"golang.org/x/sys/unix"
)

const port = 1024

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--setup" {
		if err := setupGuest(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := listenVsock(); err != nil {
		log.Fatal(err)
	}
}

func listenVsock() error {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		return err
	}
	if err := unix.Listen(fd, 128); err != nil {
		return err
	}
	for {
		client, addr, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
			continue
		}
		if err != nil {
			return err
		}
		// Only the Roomette host can request execs, not a guest-local peer.
		if peer, ok := addr.(*unix.SockaddrVM); !ok || peer.CID != unix.VMADDR_CID_HOST {
			_ = unix.Close(client)
			continue
		}
		go serve(&vsockConn{os.NewFile(uintptr(client), "vsock")})
	}
}

type vsockConn struct{ *os.File }

func (c *vsockConn) Close() error {
	if raw, err := c.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RDWR) })
	}
	return c.File.Close()
}

// Watch shutdown independently of the frame reader so even an exec whose stdin
// pipe is full is canceled on disconnect. Close shuts down the socket first,
// which also wakes this watcher after a normal exit.
func (c *vsockConn) waitForPeerShutdown() {
	ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return
	}
	defer unix.Close(ep)
	raw, err := c.SyscallConn()
	if err != nil {
		return
	}
	if e := raw.Control(func(fd uintptr) {
		err = unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, int(fd), &unix.EpollEvent{Events: unix.EPOLLRDHUP})
	}); e != nil || err != nil {
		return
	}
	var events [1]unix.EpollEvent
	for {
		if _, err := unix.EpollWait(ep, events[:], -1); !errors.Is(err, unix.EINTR) {
			return
		}
	}
}
