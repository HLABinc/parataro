//go:build !linux

package main

// box-agent runs only inside the Linux guest; this stub keeps `go build ./...` working on the Mac.
func main() { panic("box-agent: linux only") }
