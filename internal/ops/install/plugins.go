package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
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

var (
	modsListRE   = regexp.MustCompile(`(?s)\bconst MODS\b[^=]*=\s*\[(.*?)\n\]`)
	modsEntryRE  = regexp.MustCompile(`(?m)^\s*\[\s*['"]([^'"]+)['"]\s*,`)
	piSharedUnit = []string{"pi.ts", "pi_dag.ts", "pi_ipc.ts", "pi_net.ts", "pi_tools.ts", "pi_turn.ts", "host.ts"}
)

const modsToolLimit = time.Minute

// planMods plans linking (when ConfigDir != Root), validating, and typechecking <root>/mods.
func planMods(o Options) []Step {
	if o.Root == "" {
		return nil
	}
	src := filepath.Join(o.Root, "mods")
	if _, err := os.Stat(filepath.Join(src, ".claude-plugin", "plugin.json")); err != nil {
		return nil
	}
	dst := filepath.Join(o.ConfigDir, "mods")
	needLink := false
	if filepath.Clean(src) != filepath.Clean(dst) {
		own := classify(o.Root, dst)
		if own.exists && ((!own.ours && !o.Replace) || (own.dir && !own.link)) {
			return []Step{{Kind: KindMods, Name: "harness-mods", Path: dst, Status: Keep, Reason: own.reason}}
		}
		needLink = !own.link || own.linkTarget != src
	}
	return []Step{modsStepFor(o, src, dst, needLink)}
}

func modsStepFor(o Options, src, dst string, needLink bool) Step {
	step := Step{Kind: KindMods, Name: "harness-mods", Path: dst, Target: src}
	stampPath := modsStampPath(o.ConfigDir)
	_, stampErr := os.Stat(stampPath)
	_, dstErr := os.Stat(dst)
	needTypes := nativeClaude() != "" && fileMissing(filepath.Join(dst, ".claude-plugin", "types", "claude-code", "index.d.ts"))
	verifyErr := verifyModsTree(src)
	sum, hashErr := hashModsTree(src)
	if verifyErr == nil && hashErr == nil && !o.Force && !needLink && !needTypes && stampMatches(stampPath, sum) {
		step.Status, step.Reason = Unchanged, "harness-mods verified"
		return step
	}
	step.Status, step.Reason = Replace, "validate harness-mods, types, and Pi units"
	if dstErr != nil || stampErr != nil {
		step.Status = Install
	}
	return step
}

// installMods links mods when needed, verifies manifest/wiring/Pi units, refreshes engine types, and runs tsc.
func installMods(ctx context.Context, o Options, s *Step) error {
	src := filepath.Join(o.Root, "mods")
	dst := filepath.Join(o.ConfigDir, "mods")
	if filepath.Clean(src) != filepath.Clean(dst) {
		if err := link(&Step{Path: dst, Target: src}); err != nil {
			return err
		}
	}
	if err := verifyModsTree(dst); err != nil {
		return err
	}
	if err := validateModsPlugin(ctx, o, dst); err != nil {
		return err
	}
	if err := typecheckMods(ctx, dst); err != nil {
		return err
	}
	sum, err := hashModsTree(dst)
	if err != nil {
		return err
	}
	stampPath := modsStampPath(o.ConfigDir)
	if err := os.MkdirAll(filepath.Dir(stampPath), 0o755); err != nil {
		return err
	}
	if err := fsx.WriteAtomic(stampPath, []byte(sum+"\n"), 0o644); err != nil {
		return err
	}
	s.Reason = "harness-mods verified"
	return nil
}

func modsStampPath(configDir string) string {
	return filepath.Join(configDir, "state", "cache", "mods-install.sha256")
}

func fileMissing(path string) bool {
	_, err := os.Stat(path)
	return err != nil
}

func stampMatches(path, want string) bool {
	raw, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(raw)) == want
}

func verifyModsTree(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, ".claude-plugin", "plugin.json"))
	if err != nil {
		return errors.New("mods plugin manifest missing: " + err.Error())
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil || strings.TrimSpace(manifest.Name) == "" {
		return errors.New("mods plugin manifest unreadable or unnamed")
	}
	if fileMissing(filepath.Join(dir, "hooks", "hooks.json")) {
		return errors.New("mods hooks/hooks.json missing")
	}
	if err := verifyModsWired(dir); err != nil {
		return err
	}
	for _, unit := range piSharedUnit {
		if fileMissing(filepath.Join(dir, "shared", unit)) {
			return errors.New("mods Pi shared unit missing: shared/" + unit)
		}
	}
	return nil
}

func verifyModsWired(dir string) error {
	src, err := os.ReadFile(filepath.Join(dir, "hooks", "register.tsx"))
	if err != nil {
		return errors.New("mods hooks/register.tsx missing: " + err.Error())
	}
	listed := map[string]bool{}
	if m := modsListRE.FindSubmatch(src); m != nil {
		for _, entry := range modsEntryRE.FindAllSubmatch(m[1], -1) {
			listed[string(entry[1])] = true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !fileMissing(filepath.Join(dir, e.Name(), "index.ts")) && !listed[e.Name()] {
			return errors.New("mod not wired in hooks/register.tsx MODS: " + e.Name())
		}
	}
	return nil
}

func hashModsTree(dir string) (string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".claude-plugin/types" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if isModsSourceFile(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(files)
	h := sha256.New()
	for _, rel := range files {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isModsSourceFile(rel string) bool {
	return strings.HasSuffix(rel, ".ts") || strings.HasSuffix(rel, ".tsx") || strings.HasSuffix(rel, ".json")
}

func validateModsPlugin(ctx context.Context, o Options, dir string) error {
	bin := nativeClaude()
	if bin == "" {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, modsToolLimit)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "plugin", "validate", dir)
	cmd.Dir = dir
	if home, err := os.UserHomeDir(); err == nil && o.ConfigDir != "" &&
		filepath.Clean(o.ConfigDir) != filepath.Join(home, ".claude") {
		cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+o.ConfigDir)
	}
	out, err := cmd.CombinedOutput()
	text := string(out)
	_, rest, found := strings.Cut(text, "Validating hooks")
	if !found {
		return errors.New("claude plugin validate did not reach \"Validating hooks\": " + strings.TrimSpace(text))
	}
	section, _, _ := strings.Cut(rest, "Plugin directory checks")
	for line := range strings.SplitSeq(section, "\n") {
		if trimmed := strings.TrimSpace(line); strings.Contains(trimmed, "✘") {
			return errors.New("claude plugin validate: " + trimmed)
		}
	}
	if tctx.Err() != nil {
		return tctx.Err()
	}
	_ = err
	return nil
}

func typecheckMods(ctx context.Context, dir string) error {
	if fileMissing(filepath.Join(dir, ".claude-plugin", "types", "claude-code", "index.d.ts")) {
		return nil
	}
	home, _ := os.UserHomeDir()
	tsc, _ := host.ResolveToolIn(home, dir, "tsc")
	if tsc == "" {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, modsToolLimit)
	defer cancel()
	cmd := exec.CommandContext(tctx, tsc, "--noEmit", "-p", dir)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New("tsc --noEmit -p mods: " + strings.TrimSpace(string(out)))
	}
	return nil
}
