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
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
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
	return paths.NativeBinary("claude", filepath.Join(home, ".claude", "bin"))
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
		s.Open = missingLSPCommands(ctx, o, id)
		steps = append(steps, s)
	}
	return steps
}

// installPlugin installs a missing plugin at user scope; the enabledPlugins entry that adds to settings.json stays.
func installPlugin(ctx context.Context, o Options, s *Step) error {
	out, err := claudeCLI(ctx, o, pluginInstallLimit, "plugin", "install", s.Name, "--scope", "user")
	if err != nil {
		return errors.New("claude plugin install " + s.Name + ": " + cliError(out, err))
	}
	s.Reason = "installed (user)"
	return nil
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
			if srv.Command == "" {
				continue
			}
			if found, _ := host.ResolveTool(srv.Command); found != "" {
				continue
			}
			msg := srv.Command + " not on PATH; " + id + " has no language server"
			if hint := host.FixHint(srv.Command); hint != "" {
				msg += "; install: " + hint
			}
			missing = append(missing, msg)
		}
	}
	slices.Sort(missing)
	return missing
}
