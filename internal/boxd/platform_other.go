//go:build !linux

package boxd

import "fmt"

func RunGuest() error { return fmt.Errorf("boxd guests require Linux") }
