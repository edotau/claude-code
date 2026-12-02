package hosttest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// CopyTree copies src to dst keeping modes, mtimes and symlinks; an absent or empty dst is cloned copy-on-write.
func CopyTree(src, dst string) error {
	if fi, err := os.Lstat(dst); err == nil && fi.IsDir() {
		_ = os.Remove(dst) // only an empty dir goes; a non-empty dst is merged into below
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) && cloneTree(src, dst) == nil {
		return nil
	}
	return walkCopy(src, dst)
}

func walkCopy(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == src {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return copyNode(path, filepath.Join(dst, rel), d)
	})
}

func copyNode(src, target string, d fs.DirEntry) error {
	if d.IsDir() {
		return os.MkdirAll(target, 0o755)
	}
	if d.Type()&os.ModeSymlink != 0 {
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(link, target)
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}
