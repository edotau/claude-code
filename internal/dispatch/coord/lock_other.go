//go:build !unix

package coord

// withFileLock has no advisory lock off Unix; the in-process mutex still serializes one process.
func withFileLock(_ string, fn func() error) error { return fn() }
