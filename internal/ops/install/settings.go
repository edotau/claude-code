package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// seedSettings creates settings.json only when absent; O_EXCL keeps an owner file safe against a race.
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
	f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		s.Status, s.Reason = Keep, "settings.json exists; owner-edited, never rewritten"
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
