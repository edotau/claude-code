package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// seedSettings creates settings.json when absent (O_EXCL keeps an owner file safe against a race); Force replaces it.
func seedSettings(ctx context.Context, o Options, s *Step) error {
	data := o.SeedContent
	if len(data) == 0 {
		var err error
		if data, err = generateSeed(ctx, o, s); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	if s.Status == Replace {
		return replaceSettings(o, s, data)
	}
	f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		s.Status, s.Reason = Keep, ownerFile
		return nil
	}
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	s.Bytes = int64(n)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// replaceSettings copies the owner's settings.json into BackupDir, then writes the seed over it in one rename.
func replaceSettings(o Options, s *Step, data []byte) error {
	backup, err := backupSettings(o, s.Path)
	if err != nil {
		return err
	}
	if err := fsx.WriteAtomic(s.Path, data, 0o644); err != nil {
		return err
	}
	s.Bytes, s.Reason = int64(len(data)), "backup: "+backup
	return nil
}

// backupSettings copies settings.json into BackupDir under a timestamped name and returns the copy's path.
func backupSettings(o Options, path string) (string, error) {
	return backupFile(o, path, "settings.json")
}

// backupFile copies path into BackupDir as name plus a timestamp and returns the copy's path.
func backupFile(o Options, path, name string) (string, error) {
	if o.BackupDir == "" {
		return "", errors.New("no backup directory for the existing " + name + "; it was left alone")
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(o.BackupDir, 0o700); err != nil {
		return "", err
	}
	backup := filepath.Join(o.BackupDir, name+"."+time.Now().UTC().Format("20060102T150405Z"))
	return backup, fsx.WriteAtomic(backup, old, 0o600)
}

// generateSeed asks the installed hook binary for its events; without it the seed carries the status line only.
func generateSeed(ctx context.Context, o Options, s *Step) ([]byte, error) {
	hook, harness := o.installedPath("harness-hook"), o.installedPath("claude-code")
	home, _ := os.UserHomeDir()
	var events []string
	if info, err := os.Stat(hook); err != nil || info.IsDir() {
		s.Reason = "hook binary absent; seeded the status line only"
	} else if out, err := exec.CommandContext(ctx, hook, "--events").Output(); err != nil {
		s.Reason = "hook binary --events failed (" + err.Error() + "); seeded the status line only"
	} else {
		events = strings.Fields(string(bytes.TrimSpace(out)))
	}
	return SeedDocument(hook, harness, home, events)
}
