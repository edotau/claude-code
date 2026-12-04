package desktop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

type recovery struct {
	Version int         `json:"version"`
	Target  string      `json:"target"`
	Exists  bool        `json:"exists"`
	Mode    os.FileMode `json:"mode"`
	SHA256  string      `json:"sha256"`
	Data    []byte      `json:"data"`
}

func saveBackup(target string, before snapshot, directory string) (Backup, error) {
	if directory == "" {
		return Backup{}, errors.New("desktop: a backups directory is required")
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return Backup{}, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return Backup{}, err
	}
	dir, err := os.MkdirTemp(directory, "desktop-")
	if err != nil {
		return Backup{}, err
	}
	record := recovery{Version: 1, Target: target, Exists: before.exists, Mode: before.mode,
		SHA256: fsx.SHA256Bytes(before.data), Data: before.data}
	data, err := json.Marshal(record)
	if err == nil {
		err = fsx.WriteAtomic(filepath.Join(dir, "backup.json"), data, 0o600)
	}
	if err != nil {
		return Backup{}, errors.Join(err, os.RemoveAll(dir))
	}
	return Backup{Path: filepath.Join(dir, "backup.json")}, nil
}

// Revert restores bytes and permissions, or absence; the caller explicitly chooses which named backup to restore.
func Revert(backup Backup) error {
	transactions.Lock()
	defer transactions.Unlock()
	return revert(backup)
}

func revert(backup Backup) error {
	record, err := readBackup(backup)
	if err != nil {
		return err
	}
	if record.Exists {
		if err := fsx.WriteAtomic(record.Target, record.Data, record.Mode); err != nil {
			return err
		}
	} else if err := os.Remove(record.Target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	got, err := load(record.Target)
	if err != nil {
		return err
	}
	want := snapshot{data: record.Data, mode: record.Mode, exists: record.Exists}
	if !sameSnapshot(got, want) {
		return errors.New("desktop: restored config does not match backup")
	}
	return nil
}

func readBackup(backup Backup) (recovery, error) {
	data, err := os.ReadFile(backup.Path)
	if err != nil {
		return recovery{}, err
	}
	var record recovery
	if err := json.Unmarshal(data, &record); err != nil {
		return recovery{}, errors.New("desktop: invalid backup record")
	}
	if record.Version != 1 || !filepath.IsAbs(record.Target) || record.Mode != record.Mode.Perm() {
		return recovery{}, errors.New("desktop: invalid backup metadata")
	}
	if fsx.SHA256Bytes(record.Data) != record.SHA256 {
		return recovery{}, errors.New("desktop: backup checksum mismatch")
	}
	if _, err := decode(record.Data); err != nil {
		return recovery{}, err
	}
	return record, nil
}
