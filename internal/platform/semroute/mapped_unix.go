//go:build unix

package semroute

import (
	"os"
	"syscall"
)

// readTable maps the file read-only for the life of the process, so only the pages a lookup touches are loaded.
func readTable(path string, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return os.ReadFile(path)
	}
	return raw, nil
}
