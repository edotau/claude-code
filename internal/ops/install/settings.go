package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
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
	hook, harness := o.installedPath("hookd"), o.installedPath("claude-code")
	home, _ := os.UserHomeDir()
	var events []string
	if info, err := os.Stat(hook); err != nil || info.IsDir() {
		s.Reason = "hook binary absent; seeded the status line only"
	} else if out, err := exec.CommandContext(ctx, hook, "--events").Output(); err != nil {
		s.Reason = "hook binary --events failed (" + err.Error() + "); seeded the status line only"
	} else {
		events = strings.Fields(string(bytes.TrimSpace(out)))
	}
	layers, err := vendorcfg.ClaudeLayers()
	if err != nil {
		return nil, err
	}
	return SeedDocument(Seed{Layers: layers, HookBin: hook, HarnessBin: harness, Home: home, ModsDir: modsDir(o), Events: events})
}

// modsDir is <config dir>/mods when it holds the mods plugin, else "": a session the launcher does not start
// (desktop app, cloud, ssh) loads the plugin only from the settings env, since nothing sets its process env.
func modsDir(o Options) string {
	dir, err := filepath.Abs(filepath.Join(o.ConfigDir, "mods"))
	if err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "plugin.json")); err == nil {
		return dir
	}
	if o.Root == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(o.Root, "mods", ".claude-plugin", "plugin.json")); err != nil {
		return ""
	}
	own := classify(o.Root, dir)
	if !own.exists || own.ours || o.Replace {
		return dir
	}
	return ""
}

// layerSettings is raw with each top-level key and env entry the seed has and raw lacks, keys in the schema's order.
// A value the owner set stays, and the hooks block is left to reconcileHooks.
func layerSettings(raw, seed []byte) ([]byte, []string, error) {
	d, err := openHooks(raw)
	if err != nil {
		return raw, nil, err
	}
	want, err := members(bytes.TrimSpace(seed))
	if err != nil {
		return raw, nil, err
	}
	top, added := slices.Clone(d.top), []string(nil)
	for _, w := range want {
		i := slices.IndexFunc(top, func(m member) bool { return m.key == w.key })
		switch {
		case w.key == "hooks":
		case i < 0:
			var val bytes.Buffer
			if err := json.Indent(&val, w.val, d.unit, d.unit); err != nil {
				return raw, nil, err
			}
			top, added = append(top, member{w.key, val.Bytes()}), append(added, w.key)
		case w.key == "env":
			val, names, err := layerEnv(top[i].val, w.val, d.unit)
			if err != nil {
				return raw, nil, err
			}
			top[i].val, added = val, append(added, names...)
		}
	}
	return append(writeObject(ordered(top), d.unit, 0), d.tail...), added, nil
}

// layerEnv is the env block have with each entry of want it lacks.
func layerEnv(have, want json.RawMessage, unit string) (json.RawMessage, []string, error) {
	hs, err := members(have)
	if err != nil || !bytes.Equal(writeObject(hs, unit, 1), have) {
		return have, nil, errLayout
	}
	ws, err := members(want)
	if err != nil {
		return have, nil, err
	}
	var added []string
	for _, w := range ws {
		if !slices.ContainsFunc(hs, func(m member) bool { return m.key == w.key }) {
			hs, added = append(hs, w), append(added, "env."+w.key)
		}
	}
	return writeObject(hs, unit, 1), added, nil
}

// reconcileLayers gives an existing settings.json the seed's keys it lacks and the schema's key order.
func reconcileLayers(ctx context.Context, o Options, s *Step, apply bool) {
	target, err := filepath.EvalSymlinks(s.Path) // a linked settings.json stays a link
	if err != nil {
		return
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return
	}
	seed, err := generateSeed(ctx, o, &Step{})
	if err != nil {
		s.Open, s.Reason = append(s.Open, "settings not layered"), s.Reason+"; settings not layered ("+err.Error()+")"
		return
	}
	edited, added, err := layerSettings(raw, seed)
	note := "keys put in schema order"
	if len(added) > 0 {
		note = "settings added: " + strings.Join(added, ", ")
	}
	switch {
	case err != nil:
		s.Open, s.Reason = append(s.Open, "settings not layered"), s.Reason+"; settings not layered ("+err.Error()+")"
	case bytes.Equal(edited, raw):
	case !apply:
		s.Open, s.Reason = append(s.Open, note), s.Reason+"; will fix: "+note
	default:
		writeLayers(o, s, target, edited, note)
	}
}

// writeLayers replaces the file with the layered bytes; the backup is the hook edit's when this run made one, since
// backups are named to the second and a later one would replace the owner's original.
func writeLayers(o Options, s *Step, target string, edited []byte, note string) {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	var err error
	if s.Status != Replaced {
		var backup string
		backup, err = backupSettings(o, target)
		s.Reason, note = "", note+"; backup: "+backup
	}
	if err == nil {
		err = fsx.WriteAtomic(target, edited, mode)
	}
	if err != nil {
		s.Open, s.Reason = append(s.Open, note), strings.TrimPrefix(s.Reason+"; settings not layered ("+err.Error()+")", "; ")
		return
	}
	s.Status, s.Bytes = Replaced, int64(len(edited))
	s.Reason = strings.TrimPrefix(s.Reason+"; "+note, "; ")
}
