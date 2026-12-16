//go:build unix

// Package routing supplies persistence coordination shared by quota and concurrency accounting.
package routing

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// WithFileLock serializes a read/modify/replace transaction on a stable lock inode; closing the fd releases it.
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
	return fn()
}
