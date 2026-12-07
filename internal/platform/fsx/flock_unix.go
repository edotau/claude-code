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

// TryLock takes an exclusive advisory lock on an existing file without waiting; ok is false when another holder has it.
func TryLock(path string) (unlock func(), ok bool) {
	file, err := os.Open(path)
	if err != nil {
		return func() {}, true // nothing to guard: the file is gone or unreadable, which the caller reports itself
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return func() {}, false
	}
	return func() { _ = file.Close() }, true // closing the descriptor releases the lock
}
