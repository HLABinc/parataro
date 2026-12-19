package dockercli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/HLABinc/parataro/internal/boxproto"
)

func TestHermesTemplates(t *testing.T) {
	c := boxproto.Container{Id: cid, Name: "/hermes-name", Image: "sha256:deadbeef"}
	c.Config.Image = image
	c.Config.Labels = map[string]string{"hermes-workspace": "0123456789abcdef", "html": "<test>"}
	c.HostConfig.NetworkMode = "none"
	c.State.Running = true
	c.State.Status = "running"
	c.State.FinishedAt = "0001-01-01T00:00:00Z"
	i := boxproto.Image{Id: c.Image}
	i.Config.Entrypoint = []string{"/init"}
	res := boxproto.Response{Containers: []boxproto.Container{c}, Images: []boxproto.Image{i}, Info: &boxproto.Info{Driver: "roomette", SecurityOptions: []string{}}}
	for _, tc := range []struct {
		op, format, want string
		quiet            bool
	}{
		{"info", "{{.Driver}}", "roomette\n", false},
		{"info", "{{.SecurityOptions}}", "[]\n", false},
		{"image_inspect", "{{.Id}}", "sha256:deadbeef\n", false},
		{"image_inspect", "{{json .Config.Entrypoint}}", "[\"/init\"]\n", false},
		{"ps", "", "0123456789ab\n", true},
		{"ps", "{{.ID}}", "0123456789ab\n", false},
		{"ps", "{{.ID}}\t{{.State}}", "0123456789ab\trunning\n", false},
		{"ps", "{{.Names}}\t{{.Image}}", "hermes-name\t" + image + "\n", false},
		{"inspect", "{{.Id}} {{.Name}}", cid + " /hermes-name\n", false},
		{"inspect", "{{.Config.Image}}", image + "\n", false},
		{"inspect", "{{.HostConfig.NetworkMode}}", "none\n", false},
		{"inspect", "{{.State.Running}}", "true\n", false},
		{"inspect", "{{.State.FinishedAt}}", "0001-01-01T00:00:00Z\n", false},
		{"inspect", `{{index .Config.Labels "hermes-workspace"}}`, "0123456789abcdef\n", false},
		{"inspect", `{{index .Config.Labels "missing"}}`, "\n", false},
		{"inspect", `{{json (index .Config.Labels "html")}}`, "\"<test>\"\n", false},
	} {
		t.Run(tc.op+" "+tc.format, func(t *testing.T) {
			var stdout strings.Builder
			cmd := command{request: request{Request: boxproto.Request{Op: tc.op}}, format: tc.format, quiet: tc.quiet}
			if _, err := printResponse(cmd, res, &stdout, io.Discard); err != nil {
				t.Fatal(err)
			}
			checkEqual(t, stdout.String(), tc.want)
		})
	}
	var stdout strings.Builder
	if err := inspect(&stdout, "", []boxproto.Container{c}); err != nil {
		t.Fatal(err)
	}
	var got []boxproto.Container
	if err := json.Unmarshal([]byte(stdout.String()), &got); err != nil {
		t.Fatal(err)
	}
	checkEqual(t, got, []boxproto.Container{c})
	stdout.Reset()
	if err := inspect[boxproto.Container](&stdout, "", nil); err != nil {
		t.Fatal(err)
	}
	checkEqual(t, stdout.String(), "[]\n")
	stdout.Reset()
	if err := inspect(&stdout, "{{.NotAField}}", []boxproto.Container{c}); err == nil || stdout.Len() != 0 {
		t.Fatalf("invalid template: stdout=%q err=%v", stdout.String(), err)
	}
}
