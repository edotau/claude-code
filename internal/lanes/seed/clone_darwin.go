//go:build darwin

package seed

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/unix"
)

// cloneEntry clones src to dst via APFS clonefile, falling back to recursive copy on EXDEV/ENOTSUP.
func cloneEntry(src, dst string) error {
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return nil
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return copyTree(src, dst, copyFileData)
	}
	return err
}
