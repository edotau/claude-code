//go:build !unix

package fsx

import "os"

// Non-Unix callers retain O_APPEND semantics without cross-process advisory locking.
func flock(file *os.File, exclusive bool) error {
	return nil
}
