package dockercli

import (
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/HLABinc/parataro/internal/boxproto"
)

// Keep the run extensions on the wire until boxproto adopts them. An empty
// entrypoint clears the image default; an omitted one leaves it alone.
type runSpec = boxproto.RunSpec

type request struct {
	boxproto.Request
	Run *runSpec `json:",omitempty"`
}

type command struct {
	request
	format string
	quiet  bool
	pull   bool
}

func parse(args []string, lookupEnv func(string) (string, bool)) (command, error) {
	var cmd command
	if len(args) == 0 {
		return cmd, fmt.Errorf("a subcommand is required")
	}
	cmd.Op, args = args[0], args[1:]
	opts := options{values: map[string]func(string) error{}, bools: map[string]*bool{}}
	format := func() { opts.string(&cmd.format, "--format", "-f") }
	process := func(workdir, user *string, stdin *bool, env *map[string]string) {
		opts.string(workdir, "-w", "--workdir")
		opts.string(user, "-u", "--user")
		opts.boolean(stdin, "-i", "--interactive")
		opts.value(func(raw string) error {
			key, value, explicit := strings.Cut(raw, "=")
			if key == "" {
				return fmt.Errorf("empty environment variable name")
			}
			if !explicit {
				var found bool
				value, found = lookupEnv(key)
				if !found {
					delete(*env, key)
					return nil
				}
			}
			put(env, key, value)
			return nil
		}, "-e", "--env")
	}
	switch cmd.Op {
	case boxproto.OpVersion, boxproto.OpStart:
	case boxproto.OpInfo, boxproto.OpInspect:
		format()
	case "image":
		if len(args) == 0 || args[0] != "inspect" {
			return cmd, fmt.Errorf("only image inspect is supported")
		}
		cmd.Op, args = boxproto.OpImageInspect, args[1:]
		format()
	case "pull":
		cmd.Op, cmd.pull = boxproto.OpImageInspect, true
	case boxproto.OpPs:
		opts.string(&cmd.format, "--format")
		opts.boolean(&cmd.All, "-a", "--all")
		opts.boolean(&cmd.quiet, "-q", "--quiet")
		opts.list(&cmd.Filters, "--filter", "-f")
	case boxproto.OpStop:
		cmd.Timeout = 10
		opts.value(func(s string) error {
			n, err := strconv.Atoi(s)
			if err != nil || n < -1 {
				return fmt.Errorf("invalid stop timeout %q", s)
			}
			cmd.Timeout = n
			return nil
		}, "-t", "--time")
	case boxproto.OpRm:
		opts.boolean(&cmd.Force, "-f", "--force")
		opts.boolean(new(bool), "-v", "--volumes") // guests have no volumes; rm always drops their disk
	case boxproto.OpExec:
		cmd.Exec = &boxproto.ExecSpec{}
		process(&cmd.Exec.WorkingDir, &cmd.Exec.User, &cmd.Exec.Stdin, &cmd.Exec.Env)
	case boxproto.OpRun:
		run := &runSpec{}
		cmd.Run = run
		process(&run.WorkingDir, &run.User, &run.Stdin, &run.Env)
		runOptions(opts, run)
	default:
		return cmd, fmt.Errorf("unknown command %q", cmd.Op)
	}

	pos, err := opts.parse(args, cmd.Op == boxproto.OpRun || cmd.Op == boxproto.OpExec)
	if err != nil {
		return cmd, err
	}
	switch cmd.Op {
	case boxproto.OpVersion, boxproto.OpInfo, boxproto.OpPs:
		if len(pos) != 0 {
			return cmd, fmt.Errorf("%s takes no positional arguments", cmd.Op)
		}
	case boxproto.OpRun:
		if len(pos) == 0 || pos[0] == "" {
			return cmd, fmt.Errorf("run requires an image")
		}
		cmd.Run.Image, cmd.Run.Cmd = pos[0], pos[1:]
		if cmd.Run.Network == "" {
			// Hermes's throwaway cgroup probe omits --network. Default to no access.
			cmd.Run.Network = "none"
		}
	case boxproto.OpExec:
		if len(pos) < 2 || pos[0] == "" {
			return cmd, fmt.Errorf("exec requires a container and command")
		}
		cmd.Exec.Container, cmd.Exec.Cmd = pos[0], pos[1:]
	default:
		if cmd.pull && len(pos) != 1 {
			return cmd, fmt.Errorf("pull requires one image")
		}
		if len(pos) == 0 {
			return cmd, fmt.Errorf("%s requires a target", cmd.Op)
		}
		for _, target := range pos {
			if target == "" {
				return cmd, fmt.Errorf("empty target")
			}
		}
		cmd.IDs = pos
	}
	return cmd, nil
}

func runOptions(opts options, run *runSpec) {
	opts.boolean(&run.Detach, "-d", "--detach")
	opts.boolean(&run.AutoRemove, "--rm")
	opts.boolean(new(bool), "--init")
	opts.string(&run.Name, "--name")
	opts.list(&run.CapAdd, "--cap-add")
	opts.list(&run.CapDrop, "--cap-drop")
	opts.list(&run.SecurityOpt, "--security-opt")
	opts.value(func(s string) error {
		run.Entrypoint = &s
		return nil
	}, "--entrypoint")
	opts.value(func(s string) error {
		if s != "never" {
			return fmt.Errorf("only --pull=never is supported")
		}
		return nil
	}, "--pull")
	opts.value(func(s string) error {
		key, val, _ := strings.Cut(s, "=")
		if key == "" {
			return fmt.Errorf("empty label name")
		}
		put(&run.Labels, key, val)
		return nil
	}, "--label", "-l")
	opts.value(func(s string) error {
		p, val, _ := strings.Cut(s, ":")
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("tmpfs destination must be absolute")
		}
		put(&run.Tmpfs, p, val)
		return nil
	}, "--tmpfs")
	opts.value(func(s string) error {
		mode := strings.ToLower(s)
		if mode == "" || mode == "host" || mode == "container" || strings.HasPrefix(mode, "container:") {
			return fmt.Errorf("unsupported network mode %q", s)
		}
		if run.Network != "" {
			return fmt.Errorf("multiple networks are not supported")
		}
		run.Network = s
		return nil
	}, "--network", "--net")
	opts.value(func(s string) error {
		key, addr, ok := strings.Cut(s, ":")
		if host, ip, hasEquals := strings.Cut(s, "="); hasEquals && !strings.Contains(host, ":") {
			key, addr, ok = host, ip, true
		}
		if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
			addr = addr[1 : len(addr)-1]
		}
		if !ok || key == "" || (addr != "host-gateway" && net.ParseIP(addr) == nil) {
			return fmt.Errorf("invalid --add-host value %q", s)
		}
		put(&run.ExtraHosts, key, addr)
		return nil
	}, "--add-host")
	opts.value(func(s string) error {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
			return fmt.Errorf("invalid CPU limit %q", s)
		}
		run.CPUs = n
		return nil
	}, "--cpus")
	opts.value(func(s string) error {
		n, err := sizeMiB(s)
		run.MemoryMiB = n
		return err
	}, "--memory", "-m")
	opts.value(func(s string) error {
		if _, err := sizeMiB(s); err != nil {
			return err
		}
		run.ShmSize = s
		return nil
	}, "--shm-size")
	opts.value(func(s string) error {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < -1 {
			return fmt.Errorf("invalid PID limit %q", s)
		}
		run.PidsLimit = n
		return nil
	}, "--pids-limit")
	mount := func(parse func(string) (boxproto.Mount, error)) func(string) error {
		return func(s string) error {
			m, err := parse(s)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(m.Source, "/") || !strings.HasPrefix(m.Destination, "/") {
				return fmt.Errorf("bind source and destination must be absolute")
			}
			run.Mounts = append(run.Mounts, m)
			return nil
		}
	}
	opts.value(mount(volume), "-v", "--volume")
	opts.value(mount(bind), "--mount")
}

func put(m *map[string]string, key, value string) {
	if *m == nil {
		*m = map[string]string{}
	}
	(*m)[key] = value
}

type options struct {
	values map[string]func(string) error
	bools  map[string]*bool
}

func (o options) value(f func(string) error, names ...string) {
	for _, name := range names {
		o.values[name] = f
	}
}

func (o options) boolean(p *bool, names ...string) {
	for _, name := range names {
		o.bools[name] = p
	}
}

func (o options) string(p *string, names ...string) {
	o.value(func(s string) error { *p = s; return nil }, names...)
}

func (o options) list(p *[]string, names ...string) {
	o.value(func(s string) error { *p = append(*p, s); return nil }, names...)
}

func (o options) parse(args []string, stopAtTarget bool) ([]string, error) {
	var pos []string
	for len(args) != 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			return append(pos, args...), nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			pos = append(pos, arg)
			if stopAtTarget {
				return append(pos, args...), nil
			}
			continue
		}
		key, value, inline := strings.Cut(arg, "=")
		if dest := o.bools[key]; dest != nil {
			if !inline {
				*dest = true
			} else {
				b, err := strconv.ParseBool(value)
				if err != nil {
					return nil, fmt.Errorf("invalid boolean for %s", key)
				}
				*dest = b
			}
			continue
		}
		set := o.values[key]
		if set == nil {
			return nil, fmt.Errorf("unknown flag: %s", key)
		}
		if !inline {
			if len(args) == 0 {
				return nil, fmt.Errorf("flag %s requires a value", key)
			}
			value, args = args[0], args[1:]
		}
		if err := set(value); err != nil {
			return nil, err
		}
	}
	return pos, nil
}

func sizeMiB(raw string) (int64, error) {
	s := strings.ToLower(raw)
	n := strings.TrimRight(s, "abcdefghijklmnopqrstuvwxyz")
	suffix := s[len(n):]
	shift := 0
	switch suffix {
	case "", "b":
	case "k", "kb", "kib":
		shift = 10
	case "m", "mb", "mib":
		shift = 20
	case "g", "gb", "gib":
		shift = 30
	case "t", "tb", "tib":
		shift = 40
	case "p", "pb", "pib":
		shift = 50
	default:
		return 0, fmt.Errorf("invalid size %q", raw)
	}
	f, err := strconv.ParseFloat(n, 64)
	bytes := math.Ldexp(f, shift)
	if err != nil || math.IsNaN(bytes) || bytes < 0 || bytes >= 1<<63 {
		return 0, fmt.Errorf("invalid size %q", raw)
	}
	return int64(math.Ceil(bytes / (1 << 20))), nil
}
