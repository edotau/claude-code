package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

type FormatResult struct {
	Changed     bool `json:"changed"`
	BeforeBytes int  `json:"before_bytes"`
	AfterBytes  int  `json:"after_bytes"`
}

type BackupInfo struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	Bytes     int       `json:"bytes"`
}

// RestoreResult retains the recovery ID even if the subsequent write fails.
type RestoreResult struct {
	RestoredID string     `json:"restored_id"`
	Previous   BackupInfo `json:"previous"`
	Changed    bool       `json:"changed"`
}

// Format changes only whitespace; json.Indent preserves member order, duplicate keys and number spelling.
func Format(path string) (result FormatResult, err error) {
	file, before, err := openSettings(path, os.O_RDWR)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	src := bytes.TrimSpace(before)
	var out bytes.Buffer
	if err := json.Indent(&out, src, "", "  "); err != nil {
		return result, errors.New("configure: settings is not valid JSON")
	}
	out.WriteByte('\n')
	after := out.Bytes()
	result.BeforeBytes, result.AfterBytes = len(before), len(after)
	if bytes.Equal(before, after) {
		return result, nil
	}
	if err := replaceContents(path, file, after); err != nil {
		return result, err
	}
	result.Changed = true
	return result, nil
}

// Backup uses vault's timestamped settings_backups ring, including its twenty-snapshot retention limit.
func (e *Editor) Backup(path string) (result BackupInfo, err error) {
	file, raw, err := openSettings(path, os.O_RDONLY)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return e.saveBackup(raw)
}

func (e *Editor) saveBackup(raw []byte) (BackupInfo, error) {
	id, err := e.store.SaveSettingsBackup(raw)
	if err != nil {
		return BackupInfo{}, err
	}
	return backupInfo(id, len(raw))
}

func backupInfo(id string, size int) (BackupInfo, error) {
	at, err := time.Parse(time.RFC3339Nano, id)
	if err != nil {
		return BackupInfo{}, fmt.Errorf("configure: invalid backup timestamp: %w", err)
	}
	return BackupInfo{ID: id, CreatedAt: at, Bytes: size}, nil
}

// Restore reads the chosen snapshot before making the recovery backup, since the ring may evict that snapshot.
func (e *Editor) Restore(path, id string) (result RestoreResult, err error) {
	raw, err := e.store.GetSettingsBackup(id)
	if err != nil {
		return result, err
	}
	file, before, err := openSettings(path, os.O_RDWR)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	result.Previous, err = e.saveBackup(before)
	if err != nil {
		return result, err
	}
	result.RestoredID = id
	if bytes.Equal(raw, before) {
		return result, nil
	}
	if err := replaceContents(path, file, raw); err != nil {
		return result, err
	}
	result.Changed = true
	return result, nil
}

// Backups reports metadata only; snapshot contents remain in the borrowed vault.
func (e *Editor) Backups() ([]BackupInfo, error) {
	ids, err := e.store.ListSettingsBackups()
	if err != nil {
		return nil, err
	}
	out := make([]BackupInfo, 0, len(ids))
	for _, id := range ids {
		raw, err := e.store.GetSettingsBackup(id)
		if err != nil {
			return nil, err
		}
		info, err := backupInfo(id, len(raw))
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

func openSettings(path string, flags int) (*os.File, []byte, error) {
	file, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("configure: existing settings: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.Join(errors.New("configure: settings is not a regular file"), file.Close())
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, raw, nil
}

// The link's target is replaced by rename, so a reader never sees a half-written settings file and a link stays one.
func replaceContents(path string, file *os.File, after []byte) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("configure: stat settings: %w", err)
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("configure: resolve settings: %w", err)
	}
	if err := fsx.WriteAtomic(target, after, info.Mode().Perm()); err != nil {
		return fmt.Errorf("configure: write settings: %w", err)
	}
	return nil
}
