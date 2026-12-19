// parataro-box is the Docker CLI subset used by the Hermes terminal backend.
package main

import (
	"os"

	"github.com/HLABinc/parataro/internal/dockercli"
)

func main() {
	// Keep the default SIGINT/SIGTERM behavior: process death closes the socket,
	// so boxd can cancel the guest process even if local stdin or output blocks.
	os.Exit(dockercli.Run(os.Args[1:], os.Getenv("PARATARO_BOX_SOCKET"), os.Stdin, os.Stdout, os.Stderr))
}
