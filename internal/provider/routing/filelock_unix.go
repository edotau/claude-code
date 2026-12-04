//go:build unix

// Package routing supplies persistence coordination shared by quota and concurrency accounting.
package routing

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// WithFileLock serializes a read/modify/atomic-replace transaction using a separate, stable lock inode.
func WithFileLock(path string, fn func() error) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	// Closing the descriptor releases the lock even when fn fails or panics.
	return fn()
}
