package seed

import (
	"cmp"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ClonePath clones src to dst via CoW or recursive copy, skipping if dst already exists.
func ClonePath(src, dst string) error {
	_, err := os.Lstat(dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return cloneEntry(src, dst)
}

// copyTree recursively copies a file, symlink, or directory tree from src to dst; fileFn copies each regular file.
func copyTree(src, dst string, fileFn func(string, string, os.FileMode) error) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return copySymlink(src, dst)
	}
	if !info.IsDir() {
		return fileFn(src, dst, info.Mode().Perm())
	}
	return walkCopyTree(src, dst, info.Mode().Perm(), fileFn)
}

// walkCopyTree walks directory src and recreates its structure at dst using fileFn for regular files.
func walkCopyTree(src, dst string, rootPerm os.FileMode, fileFn func(string, string, os.FileMode) error) error {
	if err := os.MkdirAll(dst, rootPerm); err != nil {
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
		return copyDirNode(path, filepath.Join(dst, rel), d, fileFn)
	})
}

// copyDirNode copies a single WalkDir entry to target.
func copyDirNode(src, target string, d fs.DirEntry, fileFn func(string, string, os.FileMode) error) error {
	if d.Type()&fs.ModeSymlink != 0 {
		return copySymlink(src, target)
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	if d.IsDir() {
		return os.MkdirAll(target, info.Mode().Perm())
	}
	return fileFn(src, target, info.Mode().Perm())
}

// copySymlink recreates symlink src at dst without following it.
func copySymlink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if err := os.Symlink(target, dst); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// copyFileData copies regular file src to dst with perm using standard I/O.
func copyFileData(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	_, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Chmod(perm)
	}
	err = cmp.Or(copyErr, out.Close())
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}
