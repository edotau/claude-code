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
	_, err := writeAtomic(path, data, perm, true, false)
	return err
}

// WriteAtomicNoSync replaces path via same-directory staging and atomic rename without fsync.
// Use for regenerable or ephemeral files (formatted source, transient queues, local status) where torn reads must not
// happen but power-loss durability is unnecessary.
func WriteAtomicNoSync(path string, data []byte, perm os.FileMode) error {
	_, err := writeAtomic(path, data, perm, false, false)
	return err
}

// WriteAtomicNoSyncStat is WriteAtomicNoSync returning the staged descriptor's FileInfo (ModTime and Size match path;
// Name is the staging file's basename) without a post-rename path Stat.
func WriteAtomicNoSyncStat(path string, data []byte, perm os.FileMode) (os.FileInfo, error) {
	return writeAtomic(path, data, perm, false, true)
}

func stageTempFile(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	pattern := "." + filepath.Base(path) + ".tmp-*"
	file, err := os.CreateTemp(dir, pattern)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return nil, fmt.Errorf("create parent of %q: %w", path, mkErr)
		}
		file, err = os.CreateTemp(dir, pattern)
	}
	if err != nil {
		return nil, fmt.Errorf("stage %q: %w", path, err)
	}
	return file, nil
}

func writeAtomic(path string, data []byte, perm os.FileMode, sync, wantStat bool) (info os.FileInfo, err error) {
	file, err := stageTempFile(path)
	if err != nil {
		return nil, err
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
	if info, err = writeFile(file, data, perm, sync, wantStat); err != nil {
		return nil, fmt.Errorf("write staged %q: %w", path, err)
	}
	if err = os.Rename(temp, path); err != nil {
		return nil, fmt.Errorf("replace %q: %w", path, err)
	}
	return info, nil
}

func writeFile(file *os.File, data []byte, perm os.FileMode, sync, wantStat bool) (os.FileInfo, error) {
	_, err := file.Write(data)
	if err == nil {
		err = file.Chmod(perm)
	}
	if err == nil && sync {
		err = file.Sync()
	}
	var info os.FileInfo
	if err == nil && wantStat {
		info, err = file.Stat()
	}
	return info, errors.Join(err, file.Close())
}

// WriteIfChanged writes data to path, creating its parent, only when the file's bytes differ; it reports a write.
func WriteIfChanged(path string, data []byte, perm os.FileMode) (bool, error) {
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, data, perm)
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
		buf := make([]byte, len(line)+1)
		copy(buf, line)
		buf[len(line)] = '\n'
		data = buf
	}
	if _, err = file.Write(data); err != nil {
		return fmt.Errorf("append %q: %w", path, err)
	}
	return nil
}
