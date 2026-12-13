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

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// claudePlugin is one row of `claude plugin list --json`.
type claudePlugin struct {
	ID    string `json:"id"`
	Scope string `json:"scope"`
}

// marketplaceEntry is one row of `claude plugin marketplace list --json`.
type marketplaceEntry struct {
	Name            string `json:"name"`
	InstallLocation string `json:"installLocation"`
}

// marketplaceManifest is the part of a marketplace's .claude-plugin/marketplace.json that names LSP server commands.
type marketplaceManifest struct {
	Plugins []struct {
		Name       string `json:"name"`
		LSPServers map[string]struct {
			Command string `json:"command"`
		} `json:"lspServers"`
	} `json:"plugins"`
}

// TemplatePlugins is every plugin id the settings template enables, sorted: the install's Options.Plugins.
func TemplatePlugins() []string {
	var doc struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	if json.Unmarshal(assets.SettingsTemplate(), &doc) != nil {
		return nil
	}
	var ids []string
	for id, on := range doc.EnabledPlugins {
		if on {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// nativeClaude is the claude CLI past the harness shim in ~/.claude/bin, whose launcher is for sessions, not plugin
// commands; "" when none is on PATH.
func nativeClaude() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return findNativeBinary("claude", filepath.Join(home, ".claude", "bin"))
}

// claudeCLI runs native claude on the install's config directory within limit; the default directory sets no
// CLAUDE_CONFIG_DIR, since Claude Code keys its keychain entry by that variable.
func claudeCLI(ctx context.Context, o Options, limit time.Duration, args ...string) ([]byte, error) {
	bin := nativeClaude()
	if bin == "" {
		return nil, errors.New("claude CLI not on PATH")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	if home, err := os.UserHomeDir(); err == nil && o.ConfigDir != "" &&
		filepath.Clean(o.ConfigDir) != filepath.Join(home, ".claude") {
		cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+o.ConfigDir)
	}
	return cmd.Output()
}

// Plugin CLI limits: a listing reads local files; an install may clone the marketplace first.
const (
	pluginListLimit    = 30 * time.Second
	pluginInstallLimit = 3 * time.Minute
)

// planPlugins is one step per Options.Plugins id: install it when the CLI lists it as missing, else unchanged.
func planPlugins(o Options) []Step {
	ids := o.Plugins
	if len(ids) == 0 {
		return nil
	}
	ctx := context.Background()
	steps := make([]Step, 0, len(ids))
	if nativeClaude() == "" {
		for _, id := range ids {
			steps = append(steps, Step{Kind: KindPlugin, Name: id, Status: Absent, Reason: "claude CLI not on PATH"})
		}
		return steps
	}
	installed := map[string]string{}
	var rows []claudePlugin
	if out, err := claudeCLI(ctx, o, pluginListLimit, "plugin", "list", "--json"); err == nil && json.Unmarshal(out, &rows) == nil {
		for _, r := range rows {
			installed[r.ID] = r.Scope
		}
	}
	for _, id := range ids {
		s := Step{Kind: KindPlugin, Name: id, Status: Install}
		if scope, ok := installed[id]; ok {
			s.Status, s.Reason = Unchanged, "installed ("+scope+")"
		}
		if s.Status == Unchanged && userRepeatsPlugin(o, id) {
			s.Status, s.Reason = Keep, s.Reason+repeatNote
		}
		s.Open = missingLSPCommands(ctx, o, id)
		steps = append(steps, s)
	}
	return steps
}

// installPlugin installs a missing plugin at user scope, then drops the enabledPlugins entry it adds to settings.json.
func installPlugin(ctx context.Context, o Options, s *Step) error {
	if s.Status == Install {
		if out, err := claudeCLI(ctx, o, pluginInstallLimit, "plugin", "install", s.Name, "--scope", "user"); err != nil {
			return errors.New("claude plugin install " + s.Name + ": " + cliError(out, err))
		}
		s.Reason = "installed (user)"
	}
	return dropUserPlugin(o, s)
}

// cliError is the CLI's own message when it printed one, else the exit error.
func cliError(out []byte, err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
		return strings.TrimSpace(string(exit.Stderr))
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return msg
	}
	return err.Error()
}

// userRepeatsPlugin reports settings.json enabling id, which the template already enables for every launch.
func userRepeatsPlugin(o Options, id string) bool {
	var doc struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	raw, err := os.ReadFile(filepath.Join(o.ConfigDir, "settings.json"))
	return err == nil && json.Unmarshal(raw, &doc) == nil && doc.EnabledPlugins[id]
}

// repeatNote marks a plan reason whose plugin settings.json also enables; the edit replaces it with what it removed.
const repeatNote = "; settings.json repeats it"

// dropUserPlugin removes every template plugin settings.json also enables in one edit and one backup (the key too
// when left empty), every other byte kept; later plugin steps then find nothing to remove.
func dropUserPlugin(o Options, s *Step) error {
	s.Reason = strings.TrimSuffix(s.Reason, repeatNote)
	repeated := slices.DeleteFunc(slices.Clone(o.Plugins), func(id string) bool { return !userRepeatsPlugin(o, id) })
	if !slices.Contains(repeated, s.Name) {
		return nil
	}
	target, err := filepath.EvalSymlinks(filepath.Join(o.ConfigDir, "settings.json"))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	edited, err := withoutPlugins(raw, repeated)
	if err != nil {
		s.Open = append(s.Open, "settings.json repeats "+s.Name+"; its layout cannot be edited, remove it by hand")
		return nil
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	backup, err := backupSettings(o, target)
	if err == nil {
		err = fsx.WriteAtomic(target, edited, mode)
	}
	if err != nil { // like the hook edit: the file stays as it was and the repeat is reported, not failed
		s.Open = append(s.Open, "settings.json repeats "+strings.Join(repeated, ", ")+" ("+err.Error()+")")
		return nil
	}
	s.Reason += "; removed from settings.json, the template enables them: " + strings.Join(repeated, ", ") +
		"; backup: " + backup
	return nil
}

// withoutPlugins is raw without the enabledPlugins entries ids, or errLayout when the bytes cannot be reproduced.
func withoutPlugins(raw []byte, ids []string) ([]byte, error) {
	body := bytes.TrimRight(raw, " \t\r\n")
	unit, tail := indentUnit(raw), raw[len(body):]
	top, err := members(body)
	if err != nil || unit == "" || !bytes.Equal(writeObject(top, unit, 0), body) {
		return nil, errLayout
	}
	out := make([]member, 0, len(top))
	for _, m := range top {
		if m.key != "enabledPlugins" {
			out = append(out, m)
			continue
		}
		inner, err := members(m.val)
		if err != nil || !bytes.Equal(writeObject(inner, unit, 1), m.val) {
			return nil, errLayout
		}
		inner = slices.DeleteFunc(inner, func(p member) bool { return slices.Contains(ids, p.key) })
		if len(inner) > 0 {
			out = append(out, member{m.key, writeObject(inner, unit, 1)})
		}
	}
	return append(writeObject(out, unit, 0), tail...), nil
}

// missingLSPCommands names each LSP server command of id's marketplace entry that is not on PATH; a lookup that
// fails reports nothing.
func missingLSPCommands(ctx context.Context, o Options, id string) []string {
	name, market, ok := strings.Cut(id, "@")
	if !ok {
		return nil
	}
	var markets []marketplaceEntry
	out, err := claudeCLI(ctx, o, pluginListLimit, "plugin", "marketplace", "list", "--json")
	if err != nil || json.Unmarshal(out, &markets) != nil {
		return nil
	}
	i := slices.IndexFunc(markets, func(m marketplaceEntry) bool { return m.Name == market })
	if i < 0 {
		return nil
	}
	var manifest marketplaceManifest
	raw, err := os.ReadFile(filepath.Join(markets[i].InstallLocation, ".claude-plugin", "marketplace.json"))
	if err != nil || json.Unmarshal(raw, &manifest) != nil {
		return nil
	}
	var missing []string
	for _, p := range manifest.Plugins {
		if p.Name != name {
			continue
		}
		for _, srv := range p.LSPServers {
			if _, err := exec.LookPath(srv.Command); err != nil && srv.Command != "" {
				missing = append(missing, srv.Command+" not on PATH; "+id+" has no language server")
			}
		}
	}
	slices.Sort(missing)
	return missing
}
