package boxd

import (
	"errors"

	"github.com/adrianliechti/roomette"
)

func Status(err error) int {
	var exit *roomette.ExitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	return 1
}
