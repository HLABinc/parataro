package dockercli

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/HLABinc/parataro/internal/boxproto"
)

const (
	image = "parataro-sandbox:1"
	cid   = "0123456789abcdef"
)

func TestHermesArgv(t *testing.T) {
	// Row numbers correspond to cmd/parataro-box/COMPAT.md. Payload words are
	// representative; the wrappers and Docker flag order are from v1.0.5.
	safeEnv := []string{"-e", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "-e", "LD_PRELOAD=", "-e", "LD_LIBRARY_PATH=", "-w", "/"}
	throwaway := append([]string{"run", "--rm", "-i", "--pull", "never", "--network", "none", "--user", "0:0",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
		"--security-opt", "no-new-privileges", "--pids-limit", "64", "--label", "hermes-handback=1"}, safeEnv...)
	throwaway = append(throwaway, "--name", "hermes-handback-0123456789ab-deadbeef")
	filters := []string{"label=hermes-agent=1", "label=hermes-task-id=default", "label=hermes-profile=profile",
		"label=hermes-egress=off", "label=hermes-environment=abcdef"}
	cases := []struct {
		name, op, format string
		argv             []string
		check            func(*testing.T, command)
	}{
		{"01 version", "version", "", []string{"version"}, nil},
		{"02 info driver", "info", "{{.Driver}}", []string{"info", "--format", "{{.Driver}}"}, nil},
		{"03 info security", "info", "{{.SecurityOptions}}", []string{"info", "--format", "{{.SecurityOptions}}"}, nil},
		{"04 image entrypoint", "image_inspect", "{{json .Config.Entrypoint}}", []string{"image", "inspect", image, "--format", "{{json .Config.Entrypoint}}"}, targets(image)},
		{"05 image id", "image_inspect", "{{.Id}}", []string{"image", "inspect", image, "--format", "{{.Id}}"}, targets(image)},
		{"06 pull", "image_inspect", "", []string{"pull", image}, func(t *testing.T, c command) {
			targets(image)(t, c)
			if !c.pull {
				t.Fatal("not a pull")
			}
		}},
		{"07 run cgroup probe", "run", "", []string{"run", "--rm", "--cpus", "0.5", "--memory", "64m", "--pids-limit", "32", image, "sleep", "0"},
			func(t *testing.T, c command) {
				want := runSpec{Image: image, CPUs: 0.5, MemoryMiB: 64, PidsLimit: 32, AutoRemove: true, Network: "none", Cmd: []string{"sleep", "0"}}
				checkEqual(t, *c.Run, want)
			}},
		{"08 run sandbox", "run", "", []string{"run", "-d", "--init", "--name", "hermes-01234567", "--label", "hermes-agent=1",
			"--label", "hermes-task-id=default", "--label", "hermes-profile=profile", "--label", "hermes-egress=off",
			"--label", "hermes-environment=abcdef", "-w", "/workspace", "--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE",
			"--cap-add", "CHOWN", "--cap-add", "FOWNER", "--tmpfs", "/tmp:rw,nosuid,size=512m", "--tmpfs", "/var/tmp:rw,noexec,nosuid,size=256m",
			"--security-opt", "no-new-privileges", "--tmpfs", "/run:rw,noexec,nosuid,size=64m", "--cap-add", "SETUID", "--cap-add", "SETGID",
			"--tmpfs", "/workspace:rw,exec,size=10g", "--tmpfs", "/home:rw,exec,size=1g", "--tmpfs", "/root:rw,exec,size=1g",
			"--cpus", "1", "--memory", "1024m", "--pids-limit", "2048", "--shm-size", "1g",
			"--add-host", "host.docker.internal:host-gateway", "-v", "/shared/skills:/root/.hermes/skills:ro",
			"-e", "HERMES_TEST_VALUE", "--network", "parataro-box", image, "sleep", "infinity"}, func(t *testing.T, c command) {
			want := runSpec{
				Name: "hermes-01234567", Image: image, WorkingDir: "/workspace", Detach: true, Cmd: []string{"sleep", "infinity"},
				Labels: map[string]string{"hermes-agent": "1", "hermes-task-id": "default", "hermes-profile": "profile", "hermes-egress": "off", "hermes-environment": "abcdef"},
				Env:    map[string]string{"HERMES_TEST_VALUE": "from=client"}, CapDrop: []string{"ALL"}, CapAdd: []string{"DAC_OVERRIDE", "CHOWN", "FOWNER", "SETUID", "SETGID"},
				SecurityOpt: []string{"no-new-privileges"}, CPUs: 1, MemoryMiB: 1024, PidsLimit: 2048, ShmSize: "1g", Network: "parataro-box",
				Tmpfs: map[string]string{"/tmp": "rw,nosuid,size=512m", "/var/tmp": "rw,noexec,nosuid,size=256m", "/run": "rw,noexec,nosuid,size=64m",
					"/workspace": "rw,exec,size=10g", "/home": "rw,exec,size=1g", "/root": "rw,exec,size=1g"},
				ExtraHosts: map[string]string{"host.docker.internal": "host-gateway"},
				Mounts:     []boxproto.Mount{{Source: "/shared/skills", Destination: "/root/.hermes/skills", ReadOnly: true}},
			}
			checkEqual(t, *c.Run, want)
		}},
		{"09 exec bash", "exec", "", []string{"exec", "-w", "/", cid, "bash", "-c", "readlink -f /workspace/artifact 2>/dev/null"},
			execSpec(false, "", nil, "bash", "-c", "readlink -f /workspace/artifact 2>/dev/null")},
		{"10 exec login", "exec", "", []string{"exec", "-w", "/", "-e", "HERMES_TEST_VALUE", cid, "bash", "-l", "-c", "export -p"},
			execSpec(false, "", map[string]string{"HERMES_TEST_VALUE": "from=client"}, "bash", "-l", "-c", "export -p")},
		{"11 exec bash stdin", "exec", "", []string{"exec", "-w", "/", "-i", "-e", "HERMES_TEST_VALUE", cid, "bash", "-c", "cat"},
			execSpec(true, "", map[string]string{"HERMES_TEST_VALUE": "from=client"}, "bash", "-c", "cat")},
		{"12 streams run_in", "exec", "", []string{"exec", "-w", "/", cid, "bash", "-c", " exec id -u hermes"},
			execSpec(false, "", nil, "bash", "-c", " exec id -u hermes")},
		{"13 streams open_stream", "exec", "", []string{"exec", "-w", "/", "-i", "-u", "hermes", cid, "bash", "-c", "export X=y; exec cat"},
			execSpec(true, "hermes", nil, "bash", "-c", "export X=y; exec cat")},
		{"14 ownership find", "exec", "", slices.Concat([]string{"exec", "-i", "-u", "0:0"}, safeEnv,
			[]string{cid, "/usr/bin/find", "-P", "/workspace/file", "-maxdepth", "0", "-type", "f", "-user", "0", "-exec", "/bin/chown", "-h", "1000:1000", "{}", "+", "-print0"}),
			execSpec(true, "0:0", ownershipEnv(), "/usr/bin/find", "-P", "/workspace/file", "-maxdepth", "0", "-type", "f", "-user", "0", "-exec", "/bin/chown", "-h", "1000:1000", "{}", "+", "-print0")},
		{"15 ownership xargs", "exec", "", slices.Concat([]string{"exec", "-i", "-u", "0:0"}, safeEnv,
			[]string{cid, "/usr/bin/xargs", "-0", "-r", "/bin/chown", "-h", "0:0", "--"}),
			execSpec(true, "0:0", ownershipEnv(), "/usr/bin/xargs", "-0", "-r", "/bin/chown", "-h", "0:0", "--")},
		{"16 ownership bind", "run", "", slices.Concat(throwaway, []string{"--mount", "type=bind,src=/sandbox/home,dst=/root", "--entrypoint", "", "sha256:deadbeef",
			"find", "-P", "/root", "-xdev", "-type", "f", "-perm", "/6000", "-exec", "chmod", "ug-s", "{}", "+"}), func(t *testing.T, c command) {
			r := c.Run
			if r.Entrypoint == nil || *r.Entrypoint != "" || !r.AutoRemove || !r.Stdin || r.Detach || r.User != "0:0" || r.Network != "none" || r.Image != "sha256:deadbeef" {
				t.Fatalf("unexpected run options: %+v", r)
			}
			checkEqual(t, r.Mounts, []boxproto.Mount{{Source: "/sandbox/home", Destination: "/root"}})
			checkEqual(t, r.Env, ownershipEnv())
			checkEqual(t, r.Cmd, []string{"find", "-P", "/root", "-xdev", "-type", "f", "-perm", "/6000", "-exec", "chmod", "ug-s", "{}", "+"})
		}},
		{"17 ownership volumes-from", "", "", slices.Concat(throwaway, []string{"--volumes-from", cid, "--entrypoint", "", "sha256:deadbeef",
			"/usr/bin/xargs", "-0", "-r", "/bin/chown", "-h", "1000:1000", "--"}), nil},
		{"18 ps reuse", "ps", "{{.ID}}\t{{.State}}", []string{"ps", "-a", "--filter", filters[0], "--filter", filters[1], "--filter", filters[2],
			"--filter", filters[3], "--filter", filters[4], "--format", "{{.ID}}\t{{.State}}"}, psSpec(true, false, filters...)},
		{"19 ps expired", "ps", "{{.ID}}", []string{"ps", "-a", "--filter", filters[0], "--filter", "status=exited", "--filter", filters[2], "--format", "{{.ID}}"},
			psSpec(true, false, filters[0], "status=exited", filters[2])},
		{"20 ps media", "ps", "", []string{"ps", "-q", "--filter", filters[0]}, psSpec(false, true, filters[0])},
		{"21 ps image switch", "ps", "{{.Names}}\t{{.Image}}", []string{"ps", "-a", "--filter", filters[0], "--filter", filters[2], "--format", "{{.Names}}\t{{.Image}}"}, psSpec(true, false, filters[0], filters[2])},
		{"22 inspect finish", "inspect", "{{.State.FinishedAt}}", []string{"inspect", "--format", "{{.State.FinishedAt}}", cid}, targets(cid)},
		{"23 inspect workspace", "inspect", `{{index .Config.Labels "hermes-workspace"}}`, []string{"inspect", "--format", `{{index .Config.Labels "hermes-workspace"}}`, cid}, targets(cid)},
		{"24 inspect image", "inspect", "{{.Config.Image}}", []string{"inspect", "--format", "{{.Config.Image}}", cid}, targets(cid)},
		{"25 inspect network", "inspect", "{{.HostConfig.NetworkMode}}", []string{"inspect", "--format", "{{.HostConfig.NetworkMode}}", cid}, targets(cid)},
		{"26 inspect full", "inspect", "", []string{"inspect", cid}, targets(cid)},
		{"27 inspect running", "inspect", "{{.State.Running}}", []string{"inspect", "-f", "{{.State.Running}}", cid}, targets(cid)},
		{"28 start", "start", "", []string{"start", cid}, targets(cid)},
		{"29 stop", "stop", "", []string{"stop", "-t", "10", cid}, func(t *testing.T, c command) {
			targets(cid)(t, c)
			checkEqual(t, c.Timeout, 10)
		}},
		{"30 rm force", "rm", "", []string{"rm", "-f", "-v", "hermes-01234567"}, func(t *testing.T, c command) {
			targets("hermes-01234567")(t, c)
			checkEqual(t, c.Force, true)
		}},
		{"31 rm plain", "rm", "", []string{"rm", "-v", cid}, func(t *testing.T, c command) {
			targets(cid)(t, c)
			checkEqual(t, c.Force, false)
		}},
		{"33 ps workspace", "ps", "{{.ID}}", []string{"ps", "-a", "--filter", filters[0], "--filter", "label=hermes-workspace=0123456789abcdef", "--format", "{{.ID}}"},
			psSpec(true, false, filters[0], "label=hermes-workspace=0123456789abcdef")},
		{"34 inspect mounts", "inspect", "{{json .Mounts}}", []string{"inspect", "--format", "{{json .Mounts}}", cid}, targets(cid)},
		{"35 exec kill", "exec", "", []string{"exec", cid, "bash", "-c", "kill -TERM -- -42"}, func(t *testing.T, c command) {
			if c.Exec == nil || c.Exec.WorkingDir != "" || c.Exec.Stdin {
				t.Fatalf("exec = %+v", c.Exec)
			}
		}},
		{"32 create storage-opt", "", "", []string{"create", "--storage-opt", "size=1m", "hello-world"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := parse(tc.argv, func(k string) (string, bool) { return "from=client", k == "HERMES_TEST_VALUE" })
			if tc.op == "" {
				if err == nil {
					t.Fatal("unsupported argv accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkEqual(t, cmd.Op, tc.op)
			checkEqual(t, cmd.format, tc.format)
			if tc.check != nil {
				tc.check(t, cmd)
			}
		})
	}
}

func TestRunAndExecVariants(t *testing.T) {
	t.Run("run bind and override flags", func(t *testing.T) {
		cmd, err := parse([]string{"run", "--network=none", "--memory=1.5g", "--pids-limit=-1", "--entrypoint=/bin/sh", "-v", "/shared:/guest:rw",
			"--mount", `type=bind,"source=/shared/file,here",target=/file,readonly=true`, "-e", "DEL=prefix", "-e", "DEL", "-e", "KEY=v=2", "-e", "EMPTY=", image, "-c", "echo --privileged"},
			func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatal(err)
		}
		r := cmd.Run
		checkEqual(t, r.Network, "none")
		checkEqual(t, r.MemoryMiB, int64(1536))
		checkEqual(t, r.PidsLimit, int64(-1))
		checkEqual(t, *r.Entrypoint, "/bin/sh")
		checkEqual(t, r.Mounts, []boxproto.Mount{{Source: "/shared", Destination: "/guest"}, {Source: "/shared/file,here", Destination: "/file", ReadOnly: true}})
		checkEqual(t, r.Env, map[string]string{"KEY": "v=2", "EMPTY": ""})
		checkEqual(t, r.Cmd, []string{"-c", "echo --privileged"})
	})
	t.Run("exec stdin from missing env and opaque args", func(t *testing.T) {
		cmd, err := parse([]string{"exec", "-e", "UNSET", cid, "cmd", "--device", "/dev/example"}, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatal(err)
		}
		checkEqual(t, *cmd.Exec, boxproto.ExecSpec{Container: cid, Cmd: []string{"cmd", "--device", "/dev/example"}})
	})
}

func TestRunRejectsUnsupportedOptions(t *testing.T) {
	for _, flags := range [][]string{
		{"--bogus"}, {"--privileged"}, {"--device", "/dev/example"}, {"--pid", "host"}, {"--ipc=host"}, {"--uts", "host"}, {"--userns=host"},
		{"--network", "host"}, {"--network=container:other"}, {"--network=none", "--net=parataro-box"}, {"--mount", "type=volume,src=foo,dst=/foo"},
		{"--mount", "src=/foo,dst=/foo"}, {"--mount", "type=bind,src=/foo,dst=/foo,bind-propagation=shared"}, {"--mount", "type=bind,src=/foo,source=/other,dst=/foo"},
		{"-v", "/src:/dst:ro,z"}, {"-v", "/src:/dst:Z"}, {"-v", "volume:/dst"}, {"--tmpfs", "relative"},
		{"--cpus", "NaN"}, {"--memory", "99999999999999g"}, {"--pids-limit", "-2"}, {"--pull=always"},
	} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			args := slices.Concat([]string{"run"}, flags, []string{image, "true"})
			var stderr strings.Builder
			code := Run(args, "/unreachable/socket", nil, nil, &stderr)
			if code != 125 || !strings.HasPrefix(stderr.String(), "docker: Error response from daemon: ") || strings.Contains(stderr.String(), "cannot connect") {
				t.Fatalf("status %d, stderr %q: expected rejection before socket access", code, stderr.String())
			}
		})
	}
}

func checkEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func targets(want ...string) func(*testing.T, command) {
	return func(t *testing.T, c command) { checkEqual(t, c.IDs, want) }
}

func execSpec(stdin bool, user string, env map[string]string, argv ...string) func(*testing.T, command) {
	return func(t *testing.T, c command) {
		checkEqual(t, *c.Exec, boxproto.ExecSpec{Container: cid, Cmd: argv, Stdin: stdin, User: user, Env: env, WorkingDir: "/"})
	}
}

func psSpec(all, quiet bool, filters ...string) func(*testing.T, command) {
	return func(t *testing.T, c command) {
		checkEqual(t, c.All, all)
		checkEqual(t, c.quiet, quiet)
		checkEqual(t, c.Filters, filters)
	}
}

func ownershipEnv() map[string]string {
	return map[string]string{"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LD_PRELOAD": "", "LD_LIBRARY_PATH": ""}
}
