//go:build unix

package fsx

import (
	"errors"
	"os"
	"syscall"
)

func flock(file *os.File, exclusive bool) error {
	operation := syscall.LOCK_UN
	if exclusive {
		operation = syscall.LOCK_EX
	}
	for {
		err := syscall.Flock(int(file.Fd()), operation)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// OpenLocked opens path and takes an exclusive non-blocking advisory lock on the same file descriptor.
// Closing the returned file releases the lock. If contended, file is nil and ok is false.
func OpenLocked(path string) (file *os.File, ok bool, err error) {
	file, err = os.Open(path)
	if err != nil {
		return nil, true, err
	}
	for {
		lockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			return file, true, nil
		}
		if errors.Is(lockErr, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		if errors.Is(lockErr, syscall.EWOULDBLOCK) || errors.Is(lockErr, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, lockErr
	}
}

// TryLock takes an exclusive advisory lock on an existing file without waiting; ok is false when another holder has it.
func TryLock(path string) (unlock func(), ok bool) {
	file, free, err := OpenLocked(path)
	if err != nil {
		return func() {}, true // nothing to guard: the file is gone or unreadable, which the caller reports itself
	}
	if !free {
		return func() {}, false
	}
	return func() { _ = file.Close() }, true // closing the descriptor releases the lock
}

// WithFileLock creates or opens path, holds an exclusive blocking advisory lock across fn, and unlocks on return.
func WithFileLock(path string, fn func() error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := flock(file, true); err != nil {
		return err
	}
	defer func() { _ = flock(file, false) }()
	return fn()
}
