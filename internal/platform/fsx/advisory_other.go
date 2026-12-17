//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package fsx

import (
	"errors"
	"os"
)

func tryAdvisoryLock(_ *os.File, _ bool) (bool, error) {
	return false, errors.ErrUnsupported
}
