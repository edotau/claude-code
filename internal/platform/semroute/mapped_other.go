//go:build !unix

package semroute

import "os"

// readTable reads the whole file where it cannot be mapped.
func readTable(path string, _ int64) ([]byte, error) { return os.ReadFile(path) }
