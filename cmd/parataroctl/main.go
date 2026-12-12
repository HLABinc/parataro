// parataroctl is parataro's ops helper in Go, replacing bin/status.py and the
// inline shell+python parts of bin/parataro: status, allowlist, stop, resume, meet-pinned.
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// slackAPI is a variable so tests can point it at a fake Slack; never log tokens.
var slackAPI = "https://slack.com/api"

func newClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

func usage() int {
	fmt.Fprint(os.Stderr, `usage: parataroctl status HOME [--hermes PATH]
       parataroctl allowlist HOME
       parataroctl stop HOME
       parataroctl resume HOME
       parataroctl meet-pinned PLUGINS_DIR SHA
`)
	return 2
}

func run(args []string, stdout io.Writer) int {
	if len(args) == 0 {
		return usage()
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "status":
		if len(rest) == 0 {
			return usage()
		}
		home, hermes := rest[0], "hermes"
		for i := 1; i < len(rest); i++ {
			switch {
			case rest[i] == "--hermes" && i+1 < len(rest):
				hermes = rest[i+1]
				i++
			case strings.HasPrefix(rest[i], "--"):
				return usage()
			default:
				hermes = rest[i] // positional form, how bin/parataro calls status.py today
			}
		}
		return runStatus(home, hermes, stdout)
	case "allowlist", "stop", "resume":
		if len(rest) != 1 {
			return usage()
		}
		var err error
		switch cmd {
		case "allowlist":
			err = allowlist(rest[0], stdout)
		case "stop":
			err = stop(rest[0], stdout)
		default:
			err = resume(rest[0], stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "parataroctl: "+err.Error())
			return 1
		}
		return 0
	case "meet-pinned":
		if len(rest) != 2 {
			return usage()
		}
		if !meetPinned(rest[0], rest[1]) {
			return 1
		}
		return 0
	}
	return usage()
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}
