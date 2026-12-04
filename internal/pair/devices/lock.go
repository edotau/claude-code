//go:build unix

package devices

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// A separate inode keeps the lock stable while devices.json is replaced by rename.
func lockRegistry(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open device registry lock: %w", err)
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock device registry: %w", err), file.Close())
	}
	return file, nil
}
