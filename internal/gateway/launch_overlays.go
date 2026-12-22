package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

func applyLaunchOverlays(target *launch.Target, passthrough []string) {
	switch target.Agent {
	case route.AgentGemini:
		target.VendorSettings = loadVendorSettings(target.Agent)
	case route.AgentCopilot:
		target.CopilotFlags = append(target.CopilotFlags, loadCopilotFlagOverlay(passthrough, false)...)
	case route.AgentCodex:
		gate := effectiveScanGate(target.ScanGate, nil, target.HarnessEnv)
		target.CodexFlags = append(target.CodexFlags, loadCodexFlagOverlay(gate, passthrough)...)
	case route.AgentOpencode:
		target.OpencodePermissions, target.OpencodeAuto = loadOpencodeOverlay()
		target.VendorSettings = loadVendorSettings(target.Agent)
	}
}

func applyDispatchOverlays(target *launch.Target, specEnv []string) {
	switch target.Agent {
	case route.AgentCopilot:
		target.CopilotDenyFlags = loadCopilotFlagOverlay(nil, true)
	case route.AgentCodex:
		gate := effectiveScanGate("", specEnv, target.HarnessEnv)
		target.CodexFlags = append(target.CodexFlags, loadCodexFlagOverlay(gate, nil)...)
	case route.AgentOpencode:
		target.OpencodePermissions, _ = loadOpencodeOverlay()
	}
}

func effectiveScanGate(explicit event.ScanGateMode, specEnv, harnessEnv []string) string {
	if explicit != "" {
		return string(explicit)
	}
	for _, src := range [][]string{specEnv, os.Environ(), harnessEnv} {
		if v := lookupEnvValue(src, event.ScanGateEnv); v != "" {
			return v
		}
		if v := lookupEnvValue(src, event.ScanGateAltEnv); v != "" {
			return v
		}
	}
	return string(event.ScanGateAuto)
}

func lookupEnvValue(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			val = strings.TrimSpace(v)
		}
	}
	return val
}

func loadCopilotFlagOverlay(passthrough []string, denyOnly bool) []string {
	claudeRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	cpRaw, _ := os.ReadFile(filepath.Join(paths.CopilotHome(), "settings.json"))
	app, _ := vendorcfg.ReadCopilotAppSettings(cpRaw, os.Getenv("COPILOT_ALLOW_ALL"))
	home, _ := os.UserHomeDir()
	flags, err := vendorcfg.MapClaudeToCopilotFlags(claudeRaw, app, home, passthrough, denyOnly)
	if err != nil {
		return nil
	}
	return flags
}

func loadCodexFlagOverlay(scanGate string, passthrough []string) []string {
	claudeRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	cxRaw, _ := os.ReadFile(filepath.Join(paths.CodexHome(), "config.toml"))
	app, _ := vendorcfg.ReadCodexAppSettings(cxRaw)
	flags, err := vendorcfg.MapClaudeToCodexFlags(claudeRaw, app, scanGate, passthrough)
	if err != nil {
		return nil
	}
	return flags
}

func loadOpencodeOverlay() (string, bool) {
	claudeRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return "", false
	}
	home, _ := os.UserHomeDir()
	rules, err := vendorcfg.MapClaudeToOpencodePermissions(claudeRaw, home)
	if err != nil || len(rules) == 0 {
		return "", false
	}
	encoded, err := json.Marshal(rules)
	if err != nil {
		return "", false
	}
	var doc struct {
		Permissions struct {
			DefaultMode string `json:"defaultMode"`
		} `json:"permissions"`
	}
	_ = json.Unmarshal(claudeRaw, &doc)
	return string(encoded), strings.EqualFold(strings.TrimSpace(doc.Permissions.DefaultMode), "bypassPermissions")
}

// OpencodeProvider names the opencode provider for a hop: wire-native when proxied, else custom or native id.
func OpencodeProvider(r route.Resolved) string {
	if r.ViaProxy {
		return vendorcfg.OpencodeProviderForWire(r.Wire)
	}
	if r.Endpoint != "" {
		return launch.ProxyProvider
	}
	return string(r.Provider)
}

// servedLabel is the id a profile's endpoint serves model under, shown as its name in a vendor's picker.
func servedLabel(
	reg *registry.Registry, provider route.ProviderID, profile route.ProfileID, surface route.Surface, model route.ModelID,
) string {
	if surface == route.SurfaceGateway {
		return gatewayServedPrefix + string(model)
	}
	spec, prof, ok := reg.Profile(provider, profile)
	if !ok {
		return string(model)
	}
	return string(registry.ServedInProfile(spec, prof, model, listedModels(string(provider.Login(profile)))))
}

// launchModelNames maps an OpenCode route's listed models to their served ids, the names its picker shows.
func launchModelNames(ctx context.Context, r route.Resolved, ids []string) map[string]string {
	if r.Agent != route.AgentOpencode {
		return nil
	}
	reg, err := launchRegistry(ctx, "")
	if err != nil {
		return nil
	}
	names := make(map[string]string, len(ids)+1)
	for _, id := range append(slices.Clone(ids), string(r.Model)) {
		names[id] = servedLabel(reg, r.Provider, r.Profile, r.Surface, route.ModelID(id))
	}
	return names
}

// launchModelList is the verified Databricks/AI Gateway models gemini or opencode may run, minus the launch model.
func launchModelList(ctx context.Context, r route.Resolved, profiles []route.ProfileID) []string {
	if !r.ViaProxy || (r.Agent != route.AgentGemini && r.Agent != route.AgentOpencode) ||
		(r.Agent == route.AgentGemini && r.Wire != route.WireGemini) {
		return nil
	}
	if r.Provider == route.ProviderGoogle {
		cat, _ := launchCatalog(ctx, "")
		var out []string
		for _, m := range catalogGeminiModels(cat) {
			if m.ID != r.Model {
				out = append(out, string(m.ID))
			}
		}
		return out
	}
	if !r.Provider.IsDatabricksWorkspace() {
		return nil
	}
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil
	}
	var ids []route.ModelID
	for _, c := range rows.checks {
		cell := c.Cell
		okRow := matchesVerifiedProfile(cell, r.Provider, r.Surface, profiles)
		if !okRow || cell.Model == r.Model || slices.Contains(ids, cell.Model) {
			continue
		}
		if r.Agent == route.AgentGemini && c.Wire != route.WireGemini {
			continue
		}
		ids = append(ids, cell.Model)
	}
	sortLaunchModels(r.Agent, ids)
	var out []string
	for _, id := range filterModelsForAgent(r.Agent, r.Runner, ids, nil) {
		out = append(out, string(id))
	}
	return out
}

// sortLaunchModels orders Databricks Gemini models with Argon first, followed by existing Gemini models by capability.
func sortLaunchModels(agent route.AgentID, ids []route.ModelID) {
	if agent != route.AgentGemini {
		slices.Sort(ids)
		return
	}
	slices.SortFunc(ids, compareDatabricksGeminiModels)
}

func compareDatabricksGeminiModels(a, b route.ModelID) int {
	ra, rb := databricksGeminiRank(a), databricksGeminiRank(b)
	if ra != rb {
		return ra - rb
	}
	if ra == 9 || ra == 19 {
		return strings.Compare(string(b), string(a))
	}
	return strings.Compare(string(a), string(b))
}

func databricksGeminiRank(id route.ModelID) int {
	switch id {
	case "gemini-4-argon":
		return 0
	case "gemini-4-carbon", "gemini-4-carbon-high":
		return 1
	case "gemini-4-neon":
		return 2
	case "gemini-4-hydrogen":
		return 3
	case "gemini-3-8-flash":
		return 10
	case "gemini-3-7-flash":
		return 11
	case "gemini-3-6-flash":
		return 12
	case "gemini-3-5-flash":
		return 13
	case "gemini-3-1-pro":
		return 14
	case "gemini-3-flash":
		return 15
	case "gemini-3-1-flash-lite":
		return 16
	}
	s := string(id)
	switch {
	case strings.HasPrefix(s, "gemini-4-"):
		return 9
	case strings.HasPrefix(s, "gemini-3-"):
		return 19
	default:
		return 30
	}
}

const agyBashEnvScript = `# Managed by claude-code: Antigravity non-interactive bash loader.
if [ -z "${AGY_BASH_ENV_LOADED:-}" ]; then
  export AGY_BASH_ENV_LOADED=1
  shopt -u progcomp 2>/dev/null || true
  if [ "$(uname -s)" = Darwin ]; then
    if [ -r "$HOME/.bash_profile" ]; then . "$HOME/.bash_profile"
    elif [ -r "$HOME/.profile" ]; then . "$HOME/.profile"
    elif [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"
    fi
  else
    if [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"
    elif [ -r "$HOME/.bash_profile" ]; then . "$HOME/.bash_profile"
    elif [ -r "$HOME/.profile" ]; then . "$HOME/.profile"
    fi
  fi
fi
`

const agyBashRCScript = `# Managed by claude-code: Antigravity interactive bash loader.
if [ "$(uname -s)" = Darwin ]; then
  [ -r /etc/profile ] && . /etc/profile
  if [ -r "$HOME/.bash_profile" ]; then . "$HOME/.bash_profile"
  elif [ -r "$HOME/.profile" ]; then . "$HOME/.profile"
  fi
  if [ -z "${BASH_PROFILE_LOADED:-}" ] && [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi
else
  [ -r /etc/profile ] && . /etc/profile
  if [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi
  if [ -z "${BASH_PROFILE_LOADED:-}" ]; then
    if [ -r "$HOME/.bash_profile" ]; then . "$HOME/.bash_profile"
    elif [ -r "$HOME/.profile" ]; then . "$HOME/.profile"
    fi
  fi
fi
`

// resolveAgyBash picks the preferred /etc/shells bash binary for Antigravity sessions on macOS and Linux.
func resolveAgyBash() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	var candidates []string
	if runtime.GOOS == "darwin" {
		candidates = []string{"/opt/homebrew/bin/bash", "/usr/local/bin/bash"}
	} else {
		candidates = []string{"/bin/bash", "/usr/bin/bash"}
	}
	for _, p := range candidates {
		if isExecutableFile(p) {
			return p
		}
	}
	if p, err := exec.LookPath("bash"); err == nil && isExecutableFile(p) {
		return p
	}
	if isExecutableFile("/bin/bash") {
		return "/bin/bash"
	}
	return ""
}

func agyBashScriptPaths(stateDir string) (envPath, rcPath string) {
	dir := filepath.Join(stateDir, "launch")
	return filepath.Join(dir, "agy-bashenv.sh"), filepath.Join(dir, "agy-bashrc.sh")
}

func writeScriptIfChanged(path string, want []byte) error {
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, want) {
		return nil
	}
	return fsx.WriteAtomicNoSync(path, want, 0o600)
}

func ensureAgyBashScripts(stateDir string) (string, string, error) {
	envPath, rcPath := agyBashScriptPaths(stateDir)
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		return "", "", err
	}
	if err := writeScriptIfChanged(envPath, []byte(agyBashEnvScript)); err != nil {
		return "", "", err
	}
	if err := writeScriptIfChanged(rcPath, []byte(agyBashRCScript)); err != nil {
		return "", "", err
	}
	return envPath, rcPath, nil
}

// resolveHarnessShell picks bash when available, falling back to /bin/sh on non-Windows so launches never use zsh.
func resolveHarnessShell() (string, bool) {
	if b := resolveAgyBash(); b != "" {
		return b, true
	}
	if runtime.GOOS != "windows" && isExecutableFile("/bin/sh") {
		return "/bin/sh", false
	}
	return "", false
}

// geminiLaunchSetup wires SHELL, CLAUDE_CODE_SHELL (on Claude) and BASH_ENV so launched agents always use bash or sh.
func geminiLaunchSetup(t *launch.Target, parentEnv []string, dryRun bool) {
	shellLaunchSetup(t, parentEnv, dryRun)
}

func shellLaunchSetup(t *launch.Target, parentEnv []string, dryRun bool) {
	shellBin, isBash := resolveHarnessShell()
	if shellBin == "" {
		return
	}
	t.CapEnv = append(t.CapEnv, "SHELL="+shellBin)
	if t.Agent == route.AgentClaude && lookupEnvValue(parentEnv, "CLAUDE_CODE_SHELL") == "" {
		t.CapEnv = append(t.CapEnv, "CLAUDE_CODE_SHELL="+shellBin)
	}
	if !isBash || lookupEnvValue(parentEnv, "BASH_ENV") != "" {
		return
	}
	if dryRun {
		envPath, _ := agyBashScriptPaths(paths.StateDir())
		t.CapEnv = append(t.CapEnv, "BASH_ENV="+envPath)
		return
	}
	if envPath, _, err := ensureAgyBashScripts(paths.StateDir()); err == nil {
		t.CapEnv = append(t.CapEnv, "BASH_ENV="+envPath)
	}
}

// slotRoute reruns a Claude family or CLI alias on the model the provider pins in ANTHROPIC_DEFAULT_<FAMILY>_MODEL.
func slotRoute(ctx context.Context, agent route.AgentID, lf launchFlags, r route.Resolved) (route.Resolved, bool) {
	family := slotFamily(lf)
	if agent != route.AgentClaude || family == "" {
		return route.Resolved{}, false
	}
	pinned := strings.TrimSpace(r.AgentBinding().EnvSet["ANTHROPIC_DEFAULT_"+strings.ToUpper(family)+"_MODEL"])
	if pinned == "" || pinned == lf.model || strings.ContainsAny(pinned, "{[") || route.ModelID(pinned) == r.Model {
		return route.Resolved{}, false
	}
	lf.model = pinned
	next, err := resolveLaunchRoute(ctx, agent, lf)
	return next, err == nil
}

// slotFamily is the Claude family a launch asked for by alias (opus, or default's opus row); empty for a model id.
func slotFamily(lf launchFlags) string {
	name := strings.ToLower(strings.TrimSpace(lf.model))
	if lf.alias.Name != "" {
		name, _, _ = strings.Cut(strings.TrimPrefix(string(lf.alias.Model), "claude-"), "-")
	}
	switch name {
	case "opus", "sonnet", "haiku":
		return name
	}
	return ""
}
