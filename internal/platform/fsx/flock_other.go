//go:build !unix

package fsx

import "os"

// Non-Unix callers retain O_APPEND semantics without cross-process advisory locking.
func flock(_ *os.File, _ bool) error {
	return nil
}

// OpenLocked opens path without cross-process advisory locking on non-Unix platforms.
func OpenLocked(path string) (file *os.File, ok bool, err error) {
	file, err = os.Open(path)
	return file, true, err
}

// TryLock has no advisory lock to take on this platform; every caller proceeds.
func TryLock(_ string) (unlock func(), ok bool) {
	return func() {}, true
}

// WithFileLock executes fn directly on platforms without cross-process flock support.
func WithFileLock(_ string, fn func() error) error {
	return fn()
}
