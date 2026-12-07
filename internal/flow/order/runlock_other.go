//go:build !unix

package order

import "fmt"

func withRunLock(path string, _ func() error) error {
	return fmt.Errorf("run ownership transactions require Unix advisory locks: %s", path)
}
