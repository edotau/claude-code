//go:build !unix

package fsx

import "os"

// Non-Unix callers retain O_APPEND semantics without cross-process advisory locking.
func flock(_ *os.File, _ bool) error {
	return nil
}
