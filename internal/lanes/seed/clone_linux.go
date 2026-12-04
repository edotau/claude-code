//go:build linux

package seed

import (
	"cmp"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// cloneEntry clones src to dst on Linux using FICLONE per file, falling back to a plain copy.
func cloneEntry(src, dst string) error {
	return copyTree(src, dst, cloneLinuxFile)
}

// cloneLinuxFile clones a single file via IoctlFileClone, copying with copyFileData when FICLONE is unsupported.
func cloneLinuxFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	cloneErr := unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	if cloneErr != nil && isCloneUnsupported(cloneErr) {
		_ = out.Close()
		_ = os.Remove(dst)
		return copyFileData(src, dst, perm)
	}
	if cloneErr == nil {
		cloneErr = out.Chmod(perm)
	}
	err = cmp.Or(cloneErr, out.Close())
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// isCloneUnsupported reports whether err indicates FICLONE is unsupported on the filesystem.
func isCloneUnsupported(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOSYS)
}
