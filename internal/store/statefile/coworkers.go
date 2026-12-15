package statefile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

func coworkerPath(dir string, id servers.ServerID) (string, error) {
	inst := id.Instance()
	if id.Kind() != servers.ProcCoworker || inst == "" || strings.ContainsAny(inst, `/\`) || inst == "." || inst == ".." {
		return "", fmt.Errorf("statefile: %q is not a coworker id", id)
	}
	return filepath.Join(dir, inst+".json"), nil
}

// WriteCoworker atomically writes rt to <dir>/<instance>.json with mode 0600.
func WriteCoworker(dir string, rt servers.ServerRuntime) error {
	path, err := coworkerPath(dir, rt.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rt)
	if err != nil {
		return err
	}
	return fsx.WriteAtomicNoSync(path, data, 0o600)
}

// ReadCoworkers returns every record in dir; a missing dir is empty, and unreadable files are skipped unless all fail.
func ReadCoworkers(dir string) ([]servers.ServerRuntime, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []servers.ServerRuntime
	var errs []error
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		rt, err := readCoworker(filepath.Join(dir, e.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, rt)
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func readCoworker(path string) (servers.ServerRuntime, error) {
	var rt servers.ServerRuntime
	data, err := os.ReadFile(path)
	if err != nil {
		return rt, err
	}
	if err := json.Unmarshal(data, &rt); err != nil {
		return rt, fmt.Errorf("statefile: %s: %w", path, err)
	}
	return rt, nil
}

// RemoveCoworker deletes the record for id; a missing file is not an error.
func RemoveCoworker(dir string, id servers.ServerID) error {
	path, err := coworkerPath(dir, id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
