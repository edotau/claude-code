package fsx

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteAtomic stages on the destination filesystem and syncs before rename so readers see only complete replacements.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	return writeAtomic(path, data, perm, true)
}

// WriteAtomicNoSync replaces path via same-directory staging and atomic rename without fsync.
// Use for regenerable or ephemeral files (formatted source, transient queues, local status) where torn reads must not
// happen but power-loss durability is unnecessary.
func WriteAtomicNoSync(path string, data []byte, perm os.FileMode) error {
	return writeAtomic(path, data, perm, false)
}

func writeAtomic(path string, data []byte, perm os.FileMode, sync bool) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create parent of %q: %w", path, err)
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("stage %q: %w", path, err)
	}
	temp := file.Name()
	defer func() {
		if err == nil {
			return
		}
		if removeErr := os.Remove(temp); !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	if err = writeFile(file, data, sync); err != nil {
		return fmt.Errorf("write staged %q: %w", path, err)
	}
	if err = os.Chmod(temp, perm); err != nil {
		return fmt.Errorf("chmod staged %q: %w", path, err)
	}
	if err = os.Rename(temp, path); err != nil {
		return fmt.Errorf("replace %q: %w", path, err)
	}
	return nil
}

func writeFile(file *os.File, data []byte, sync bool) error {
	_, err := file.Write(data)
	if err == nil && sync {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

// AppendLine holds the advisory lock through the complete write, including lines larger than a pipe buffer.
func AppendLine(path string, line []byte, perm os.FileMode) (err error) {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, perm)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr != nil {
			return fmt.Errorf("create parent of %q: %w", path, mkErr)
		}
		file, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, perm)
	}
	if err != nil {
		return fmt.Errorf("open append %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err = flock(file, true); err != nil {
		return fmt.Errorf("lock %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, flock(file, false)) }()
	data := line
	if len(data) == 0 || data[len(data)-1] != '\n' {
		data = append(bytes.Clone(line), '\n')
	}
	if _, err = file.Write(data); err != nil {
		return fmt.Errorf("append %q: %w", path, err)
	}
	return nil
}
