package dockercli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"text/template"

	"github.com/HLABinc/parataro/internal/boxproto"
)

func printResponse(cmd command, res boxproto.Response, stdout, stderr io.Writer) (int, error) {
	switch cmd.Op {
	case boxproto.OpVersion:
		_, err := fmt.Fprintln(stdout, "Docker version 0.1.0 (parataro-box)")
		return 0, err
	case boxproto.OpInfo:
		info := boxproto.Info{Driver: "roomette", SecurityOptions: []string{}}
		if res.Info != nil {
			info = *res.Info
			if info.Driver == "" {
				info.Driver = "roomette"
			}
		}
		if cmd.format != "" {
			return 0, render(stdout, cmd.format, []boxproto.Info{info})
		}
		if res.Text != "" {
			_, err := fmt.Fprintln(stdout, strings.TrimRight(res.Text, "\n"))
			return 0, err
		}
		_, err := fmt.Fprintln(stdout, "Storage Driver:", info.Driver)
		return 0, err
	case boxproto.OpImageInspect:
		if cmd.pull {
			return 0, nil // The image is already installed; no registry requests.
		}
		return 0, inspect(stdout, cmd.format, res.Images)
	case boxproto.OpInspect:
		return 0, inspect(stdout, cmd.format, res.Containers)
	case boxproto.OpPs:
		return 0, printPs(stdout, cmd, res.Containers)
	case boxproto.OpRun:
		if cmd.Run.Detach {
			if res.ID == "" {
				return 0, fmt.Errorf("boxd did not return a container ID")
			}
			_, err := fmt.Fprintln(stdout, res.ID)
			return 0, err
		}
		if _, err := io.WriteString(stdout, res.Stdout); err != nil {
			return 0, err
		}
		_, err := io.WriteString(stderr, res.Stderr)
		return res.ExitCode, err
	case boxproto.OpStart, boxproto.OpStop, boxproto.OpRm:
		for _, id := range cmd.IDs {
			if _, err := fmt.Fprintln(stdout, id); err != nil {
				return 0, err
			}
		}
	}
	return 0, nil
}

func inspect[T any](w io.Writer, format string, rows []T) error {
	if format != "" {
		return render(w, format, rows)
	}
	if rows == nil {
		rows = []T{}
	}
	return json.NewEncoder(w).Encode(rows)
}

func render[T any](w io.Writer, format string, rows []T) error {
	t, err := template.New("format").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			err := enc.Encode(v)
			return strings.TrimSuffix(b.String(), "\n"), err
		},
		// index is a text/template built-in.
	}).Parse(format)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	for _, row := range rows {
		if err := t.Execute(&b, row); err != nil {
			return err
		}
		b.WriteByte('\n')
	}
	_, err = b.WriteTo(w)
	return err
}

// ps uses shortened IDs and display values, not the inspect object fields.
type psRow struct {
	ID, State, Names, Image string
}

func printPs(w io.Writer, cmd command, containers []boxproto.Container) error {
	rows := make([]psRow, 0, len(containers))
	for _, c := range containers {
		img := c.Config.Image
		if img == "" {
			img = c.Image
		}
		rows = append(rows, psRow{c.Id[:min(12, len(c.Id))], c.State.Status, strings.TrimPrefix(c.Name, "/"), img})
	}
	if cmd.format != "" {
		return render(w, cmd.format, rows)
	}
	if cmd.quiet {
		return render(w, "{{.ID}}", rows)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "CONTAINER ID\tIMAGE\tSTATE\tNAMES")
	if err := render(tw, "{{.ID}}\t{{.Image}}\t{{.State}}\t{{.Names}}", rows); err != nil {
		return err
	}
	return tw.Flush()
}
