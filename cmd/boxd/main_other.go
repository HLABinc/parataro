//go:build !linux

package main

import "fmt"

func serve() error { return fmt.Errorf("boxd daemon requires Linux") }
