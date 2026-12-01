//go:build !windows

package desktopruntime

import (
	"errors"
	"os"
)

func isTransientRenameError(err error) bool {
	return errors.Is(err, os.ErrPermission)
}
