package vscode

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Backup includes absence and mode so reverting a newly created settings file restores absence, not an empty file.
type Backup struct {
	Path    string
	Target  string
	Existed bool
	Mode    os.FileMode
	SHA256  string
}

// ApplyOptions sets where Apply keeps its backup; an empty BackupDirectory means next to settings.json.
type ApplyOptions struct {
	BackupDirectory string
}

type Applied struct {
	Path    string
	Changed []Edit
	Backup  *Backup
}

// Apply checks the snapshot before writing; callers must serialize writes to the same target across processes.
func Apply(plan ChangePlan, options ApplyOptions) (Applied, error) {
	result := Applied{Path: plan.path}
	if plan.path == "" {
		return result, errors.New("vscode: Apply needs a plan from Plan")
	}
	current, exists, mode, err := readSettings(plan.path)
	if err != nil {
		return result, err
	}
	if exists != plan.existed || !bytes.Equal(current, plan.before) || mode != plan.mode {
		return result, errors.New("vscode: settings changed since planning; recompute the plan")
	}
	if !plan.changed() {
		return result, nil
	}
	backup, err := saveBackup(plan, options.BackupDirectory)
	if err != nil {
		return result, err
	}
	result.Backup = &backup
	if err := fsx.WriteAtomic(plan.path, plan.after, plan.mode); err != nil {
		return result, err
	}
	for _, edit := range plan.Edits() {
		if edit.Action != Keep {
			result.Changed = append(result.Changed, edit)
		}
	}
	return result, nil
}

func saveBackup(plan ChangePlan, directory string) (Backup, error) {
	if directory == "" {
		directory = filepath.Dir(plan.path)
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return Backup{}, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return Backup{}, err
	}
	file, err := os.CreateTemp(directory, filepath.Base(plan.path)+".backup-*")
	if err != nil {
		return Backup{}, err
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		return Backup{}, errors.Join(err, os.Remove(path))
	}
	if err := fsx.WriteAtomic(path, plan.before, 0o600); err != nil {
		return Backup{}, errors.Join(err, os.Remove(path))
	}
	return Backup{Path: path, Target: plan.path, Existed: plan.existed, Mode: plan.mode,
		SHA256: fsx.SHA256Bytes(plan.before)}, nil
}

// Revert intentionally replaces the current file; callers decide when to discard post-Apply edits.
func Revert(backup Backup) error {
	if backup.Path == "" || backup.Target == "" || backup.SHA256 == "" {
		return errors.New("vscode: incomplete backup descriptor")
	}
	raw, err := os.ReadFile(backup.Path)
	if err != nil {
		return err
	}
	if fsx.SHA256Bytes(raw) != backup.SHA256 {
		return errors.New("vscode: backup checksum mismatch")
	}
	if backup.Existed {
		return fsx.WriteAtomic(backup.Target, raw, backup.Mode)
	}
	if err := os.Remove(backup.Target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
