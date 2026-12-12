package main

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/HLABinc/parataro/internal/boxd"
	"github.com/HLABinc/parataro/internal/boxproto"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	var err error
	switch {
	case len(os.Args) == 2 && os.Args[1] == "health":
		err = health()
	case len(os.Args) == 2 && os.Args[1] == "guest":
		err = boxd.RunGuest()
	case len(os.Args) == 1:
		err = serve()
	default:
		err = fmt.Errorf("usage: boxd [health]")
	}
	if err != nil {
		slog.Error("boxd", "error", err)
		os.Exit(boxd.Status(err))
	}
}

func health() error {
	c, err := net.DialTimeout("unix", boxd.SocketPath(), 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if err := boxproto.WriteJSONLine(c, boxproto.Request{Op: boxproto.OpVersion}); err != nil {
		return err
	}
	var res boxproto.Response
	if err := boxproto.ReadJSONLine(bufio.NewReader(c), &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("version failed: %s", res.Error)
	}
	return nil
}
