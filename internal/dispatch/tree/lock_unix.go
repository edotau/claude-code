//go:build unix

package tree

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func tryRecordLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open record lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("record lock unavailable: %w", err), file.Close())
	}
	return file, nil
}
