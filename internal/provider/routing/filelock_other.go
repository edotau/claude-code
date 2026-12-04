//go:build !unix

// Package routing supplies persistence coordination shared by quota and concurrency accounting.
package routing

import "fmt"

// WithFileLock refuses unsupported persistence rather than pretending cross-process accounting is atomic.
func WithFileLock(path string, fn func() error) error {
	return fmt.Errorf("routing state locking is unsupported on this platform: %s", path)
}
