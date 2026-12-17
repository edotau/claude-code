package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	codexStreamIdleTimeoutMS = 240000
	codexDesktopBundleID     = "com.openai.codex"
	codexExtensionPrefix     = "openai.chatgpt-"
	codexExtensionID         = "openai.chatgpt"
)

type profileMatcher func(route.ProviderID, route.ProfileID) bool

func appendCodexOverlayFlags(target *launch.Target) {
	if target.Agent == route.AgentCodex {
		target.CodexFlags = append(target.CodexFlags, loadCodexOverlayFlags(target.Args)...)
	}
}

func loadCodexOverlayFlags(passthrough []string) []string {
	raw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	overlay, _ := vendorcfg.MapClaudeToCodexOverlay(raw)
	set := codexPassthroughKeys(passthrough)
	var flags []string
	for _, pair := range overlay.Overrides() {
		key, _, _ := strings.Cut(pair, "=")
		if !set[key] {
			flags = append(flags, "-c", pair)
		}
	}
	return flags
}

func codexPassthroughKeys(args []string) map[string]bool {
	keys := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		var pair string
		switch {
		case arg == "-c" || arg == "--config":
			if i+1 < len(args) {
				i++
				pair = args[i]
			}
		case strings.HasPrefix(arg, "--config="):
			pair = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c"):
			pair = strings.TrimPrefix(strings.TrimPrefix(arg, "-c"), "=")
		}
		if key, _, ok := strings.Cut(pair, "="); ok {
			keys[strings.TrimSpace(key)] = true
		}
	}
	return keys
}

func codexGUIFlagRows() []verb.HelpRow {
	return []verb.HelpRow{
		{Name: "--desktop", Summary: "one-time Codex Desktop launch; closing reverts to default sign-in"},
		{Name: "--foreground", Summary: "--ide/--vscode/--desktop: keep the terminal attached until the window ends"},
		{Name: "--ghostty", Summary: "open the CLI session in a dedicated Ghostty window"},
		{Name: "--ide", Summary: "one-time IDE launch with Codex extension; closing reverts to default sign-in"},
		{Name: "--vscode", Summary: "one-time VS Code window with Codex extension; closing reverts to default sign-in"},
	}
}

// knownProviderProfile matches a registered profile of one provider, or of any when the provider is empty.
func knownProviderProfile(ctx context.Context) profileMatcher {
	reg, err := launchRegistry(ctx, "")
	if err != nil || reg == nil {
		return nil
	}
	return func(prov route.ProviderID, prof route.ProfileID) bool {
		if prov != "" {
			_, _, ok := reg.Profile(prov, prof)
			return ok
		}
		return slices.ContainsFunc(reg.AllProviders(), func(spec registry.ProviderSpec) bool {
			_, _, ok := reg.Profile(spec.ID, prof)
			return ok
		})
	}
}

// parseProviderShorthand handles --databricks[=<profile>| <profile>] and --ai-gateway[=<profile>| <profile>].
func (lf *launchFlags) parseProviderShorthand(
	name, value string, hasValue bool, args []string, idx int, isProfile profileMatcher,
) (int, error) {
	prov := route.ProviderDatabricks
	if name == "--ai-gateway" {
		prov = route.ProviderAIGateway
	}
	if hasValue {
		if on, err := strconv.ParseBool(value); err == nil {
			lf.setBool(name, on)
			return idx, nil
		}
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return idx, fmt.Errorf("%s=%q: want true, false, or a profile name", name, value)
		}
		if lf.profile != "" && lf.profile != route.ProfileID(trimmed) {
			return idx, fmt.Errorf("%s=%q conflicts with --profile %s", name, trimmed, lf.profile)
		}
		lf.setBool(name, true)
		lf.profile = route.ProfileID(trimmed)
		return idx, nil
	}
	lf.setBool(name, true)
	if lf.profile == "" && idx+1 < len(args) && shouldConsumeInlineProfile(prov, args[idx+1], args[idx+2:], isProfile) {
		lf.profile = route.ProfileID(args[idx+1])
		return idx + 1, nil
	}
	return idx, nil
}

func shouldConsumeInlineProfile(prov route.ProviderID, cand string, rest []string, isProfile profileMatcher) bool {
	if !canBeInlineProfile(cand) {
		return false
	}
	if isProfile != nil && isProfile(prov, route.ProfileID(cand)) {
		return true
	}
	return hasTrailingLauncherFlag(rest)
}

var nonProfileSubcommands = map[string]bool{
	"app": true, "app-server": true, "cloud": true, "debug": true, "doctor": true, "e": true,
	"exec": true, "fork": true, "help": true, "login": true, "logout": true, "mcp": true,
	"plugin": true, "plugins": true, "resume": true, "review": true, "run": true, "sandbox": true,
	"science": true, "serve": true, "update": true, "upgrade": true,
}

func canBeInlineProfile(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") {
		return false
	}
	if strings.ContainsAny(s, "/\\ \t\r\n") {
		return false
	}
	return !nonProfileSubcommands[s]
}

var trailingLauncherFlags = map[string]bool{
	"--account": true, "--ai-gateway": true, "--apikey": true, "--auth": true, "--databricks": true,
	"--desktop": true, "--direct": true, "--dry-run": true, "--effort": true, "--foreground": true,
	"--ghostty": true, "--ide": true, "--model": true, "--oauth": true, "--provider": true,
	"--proxy": true, "--scan-gate": true, "--vault": true, "--vscode": true,
}

func hasTrailingLauncherFlag(rest []string) bool {
	for _, tok := range rest {
		if tok == "--" {
			return false
		}
		flagName, _, _ := strings.Cut(tok, "=")
		if trailingLauncherFlags[flagName] {
			return true
		}
	}
	return false
}

func codexGUIBinPath(gui string) (string, error) {
	switch gui {
	case "desktop":
		return codexDesktopGUIBinPath()
	case "vscode":
		return vscodeGUIBinPath()
	case "ide":
		host, err := resolveCodexIDEHost("ide")
		return host.bin, err
	case "ghostty":
		return ghosttyGUIBinPath()
	}
	return vendorBinPath(route.AgentCodex, "")
}

func codexDesktopGUIBinPath() (string, error) {
	if runtime.GOOS == "darwin" {
		for _, p := range macAppBinCandidates("Codex.app", "Contents/MacOS/Codex") {
			if isExecutableFile(p) {
				return p, nil
			}
		}
		for _, p := range macAppBinCandidates("ChatGPT.app", "Contents/MacOS/ChatGPT") {
			appRoot := filepath.Dir(filepath.Dir(filepath.Dir(p)))
			if isExecutableFile(p) && isCodexDesktopBundle(appRoot) {
				return p, nil
			}
		}
	}
	path, err := lookVendor("codex-desktop")
	if err != nil {
		return "codex-desktop", err
	}
	return path, nil
}

// isCodexDesktopBundle distinguishes Codex Desktop (com.openai.codex) from the non-Codex consumer ChatGPT app.
func isCodexDesktopBundle(appRoot string) bool {
	if _, err := os.Stat(filepath.Join(appRoot, "Contents", "Resources", "com.openai.codex.manifest")); err == nil {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(appRoot, "Contents", "Info.plist"))
	return err == nil && bytes.Contains(raw, []byte(codexDesktopBundleID))
}

func defaultCodexDesktopDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Codex")
	}
	return filepath.Join(home, ".config", "Codex")
}

func execCodexGUIPlan(
	ctx context.Context, name string, target launch.Target, access launch.Access, plan launch.Plan, streams verb.IO,
) int {
	switch target.GUI {
	case "desktop":
		return runCodexDesktopSession(ctx, name, target, access, plan, streams)
	case "ide", "vscode":
		return runCodexIDESession(ctx, name, target, access, plan, streams)
	}
	return verb.FailRuntime(streams, name, syscall.Exec(plan.Bin, plan.Argv, plan.Env))
}

var codexSharedHomeEntries = []string{
	"AGENTS.md", "agents", "history.jsonl", "hooks.json", "installation_id",
	"memories_1.sqlite", "packages", "plugins", "rules", "sessions", "skills", "vendor_imports",
}

// prepareCodexGUIHome builds an isolated CODEX_HOME for routed GUI launches so ~/.codex/config.toml stays untouched.
func prepareCodexGUIHome(target launch.Target, access launch.Access, parentEnv []string) (string, func(), error) {
	srcHome := paths.CodexHome()
	if !target.Routed() {
		return srcHome, func() {}, nil
	}
	tmpHome, err := os.MkdirTemp("", "claude-code-codex-home-*")
	if err != nil {
		return "", func() {}, fmt.Errorf("create isolated CODEX_HOME: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpHome) }
	if err := populateCodexGUIHome(srcHome, tmpHome, target, access, parentEnv); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return tmpHome, cleanup, nil
}

func populateCodexGUIHome(srcHome, tmpHome string, target launch.Target, access launch.Access, parentEnv []string) error {
	for _, entry := range codexSharedHomeEntries {
		src := filepath.Join(srcHome, entry)
		if _, err := os.Stat(src); err == nil {
			_ = os.Symlink(src, filepath.Join(tmpHome, entry))
		}
	}
	copyOptionalFile(filepath.Join(srcHome, ".codex-global-state.json"), filepath.Join(tmpHome, ".codex-global-state.json"))
	cfgBytes, err := buildCodexGUIConfig(srcHome, target, access, parentEnv)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(tmpHome, "config.toml"), cfgBytes, 0o600)
}

func buildCodexGUIConfig(srcHome string, target launch.Target, access launch.Access, parentEnv []string) ([]byte, error) {
	have, err := os.ReadFile(filepath.Join(srcHome, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read codex config.toml: %w", err)
	}
	want, err := vendorcfg.SpliceTOML(have, []string{"profile"}, vendorcfg.Remove{})
	if err != nil {
		want = slices.Clone(have)
	}
	if raw, serr := assets.LayeredSettings(paths.ConfigDir()); serr == nil {
		overlay, _ := vendorcfg.MapClaudeToCodexOverlay(raw)
		if next, berr := vendorcfg.SpliceCodexBaseline(want, overlay); berr == nil {
			want = next
		}
	}
	want, err = vendorcfg.SpliceCodexProxyProvider(want, vendorcfg.CodexProxyConfig{
		Provider:            launch.ProxyProvider,
		BaseURL:             launch.AgentEndpoint(target.Route, access),
		Model:               routedCodexModel(target.Route),
		Effort:              codexGUIEffort(target.Route.Effort),
		CatalogPath:         target.CodexCatalog,
		StreamIdleTimeoutMS: codexStreamIdleTimeoutMS,
	})
	if err != nil {
		return nil, fmt.Errorf("splice codex proxy provider: %w", err)
	}
	return spliceCodexShellPolicy(want, target, parentEnv)
}

func spliceCodexShellPolicy(want []byte, target launch.Target, parentEnv []string) ([]byte, error) {
	edits := []struct {
		path []string
		val  any
	}{
		{[]string{"shell_environment_policy", "inherit"}, "all"},
		{[]string{"shell_environment_policy", "filters", "OPENAI_API_KEY"}, "exclude"},
	}
	if gate := resolveCodexGUIScanGate(target, parentEnv); gate != "" {
		edits = append(edits, struct {
			path []string
			val  any
		}{[]string{"shell_environment_policy", "set", "SCAN_GATE"}, gate})
	}
	for _, e := range edits {
		var err error
		if want, err = vendorcfg.SpliceTOML(want, e.path, e.val); err != nil {
			return nil, fmt.Errorf("splice codex shell policy: %w", err)
		}
	}
	return want, nil
}

func routedCodexModel(r route.Resolved) string {
	if !r.ViaProxy {
		return r.DisplayModel()
	}
	return string(r.Model)
}

func codexGUIEffort(effort route.Effort) string {
	if effort == route.EffortMinimal {
		return string(route.EffortLow)
	}
	return string(effort)
}

func resolveCodexGUIScanGate(t launch.Target, parent []string) string {
	if t.ScanGate != "" {
		return string(t.ScanGate)
	}
	for _, src := range [][]string{parent, t.HarnessEnv} {
		if v := lookupEnvValue(src, "SCAN_GATE"); v != "" {
			return v
		}
		if v := lookupEnvValue(src, "CLAUDE_CODE_SCAN_GATE"); v != "" {
			return v
		}
	}
	return ""
}

func copyOptionalFile(src, dst string) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(dst, raw, 0o600)
}

func withEnvOverrides(base []string, kv ...string) []string {
	drop := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		drop = append(drop, kv[i])
	}
	env := proc.ScrubEnv(base, proc.EnvRules{DropNames: drop})
	for i := 0; i+1 < len(kv); i += 2 {
		env = append(env, kv[i]+"="+kv[i+1])
	}
	return env
}

// runCodexDesktopSession runs Codex Desktop (com.openai.codex) on an isolated CODEX_HOME and user-data-dir.
func runCodexDesktopSession(
	ctx context.Context, verbName string, target launch.Target, access launch.Access, plan launch.Plan, streams verb.IO,
) int {
	codexHome, cleanHome, err := prepareCodexGUIHome(target, access, plan.Env)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer cleanHome()
	args := append([]string(nil), plan.Argv[1:]...)
	env := withEnvOverrides(plan.Env, "CODEX_HOME", codexHome)
	defaultDir := defaultCodexDesktopDataDir()
	if !hasArgPrefix(args, "--user-data-dir") && (target.Routed() || electronLocked(defaultDir)) {
		tmpUserDir, err := prepareCodexDesktopUserDir(defaultDir)
		if err != nil {
			return verb.FailRuntime(streams, verbName, err)
		}
		defer func() { _ = os.RemoveAll(tmpUserDir) }()
		args = append([]string{"--user-data-dir=" + tmpUserDir}, args...)
	}
	if userDir := flagValue(args, "--user-data-dir"); userDir != "" {
		env = withEnvOverrides(env, "CODEX_ELECTRON_USER_DATA_PATH", userDir, "CODEX_APP_SERVER_FORCE_CLI", "1")
	}
	if !hasPositionalDir(args) {
		if dir := desktopTargetFolder(args); dir != "" {
			args = append(args, dir)
		}
	}
	return superviseGUIProcess(ctx, verbName, plan.Bin, args, env, plan.Label, "session", streams)
}

func prepareCodexDesktopUserDir(defaultDir string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "claude-code-codex-desktop-*")
	if err != nil {
		return "", fmt.Errorf("create Codex Desktop user-data-dir: %w", err)
	}
	if defaultDir != "" {
		copyOptionalFile(filepath.Join(defaultDir, "Local State"), filepath.Join(tmpDir, "Local State"))
		copyOptionalFile(filepath.Join(defaultDir, "Default", "Preferences"), filepath.Join(tmpDir, "Default", "Preferences"))
	}
	return tmpDir, nil
}

func hasPositionalDir(args []string) bool {
	positional := false
	for _, a := range args {
		if !positional && a == "--" {
			positional = true
			continue
		}
		if !positional && strings.HasPrefix(a, "-") {
			continue
		}
		if info, err := os.Stat(a); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func superviseGUIProcess(
	ctx context.Context, verbName, bin string, args, env []string, label, kind string, streams verb.IO,
) int {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(streams.Out, "%s — one-time %s; close window to return to default sign-in\n", label, kind)
	cmd := exec.CommandContext(sigCtx, bin, args...)
	cmd.Env = env
	cmd.Stderr = streams.Err
	proc.PrepareGroup(cmd)
	cmd.Cancel = func() error { return proc.SignalGroup(cmd.Process, false) }
	cmd.WaitDelay = vscodeDetachThresh
	start := time.Now()
	err := cmd.Run()
	if err == nil && time.Since(start) < vscodeDetachThresh && sigCtx.Err() == nil {
		waitElectronExit(sigCtx, flagValue(args, "--user-data-dir"))
	}
	if sigCtx.Err() != nil {
		_ = proc.SignalGroup(cmd.Process, false)
	}
	fmt.Fprintln(streams.Out, "Session closed; default sign-in restored.")
	if err != nil && sigCtx.Err() == nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		return verb.FailRuntime(streams, verbName, err)
	}
	return verb.ExitOK
}

// Electron launchers can exit before the window acquires its lock; keep session files until the window closes.
func waitElectronExit(ctx context.Context, dataDir string) {
	if dataDir == "" {
		return
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	deadline := time.Now().Add(vscodeDetachThresh)
	for electronLocked(dataDir) || time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type codexIDEHost struct {
	name           string
	bin            string
	ipcSock        string
	defaultDataDir string
	defaultExtDir  string
}

func resolveCodexIDEHost(gui string) (codexIDEHost, error) {
	home, _ := os.UserHomeDir()
	if gui == "ide" {
		if p, err := antigravityIDECLIPath(); err == nil {
			return codexIDEHost{
				name: "Antigravity IDE", bin: p,
				defaultDataDir: defaultGeminiGUIDataDir("ide"),
				defaultExtDir:  codexIDEExtDir(home, ".antigravity-ide"),
			}, nil
		}
		if p, err := cursorIDECLIPath(); err == nil {
			return codexIDEHost{
				name: "Cursor", bin: p,
				defaultDataDir: macOrLinuxDataDir(home, "Cursor"),
				defaultExtDir:  codexIDEExtDir(home, ".cursor"),
			}, nil
		}
	}
	codeBin, ipcSock, err := resolveVSCodeCLI()
	if err != nil {
		return codexIDEHost{name: "VS Code", bin: "code"}, err
	}
	return codexIDEHost{
		name: "VS Code", bin: codeBin, ipcSock: ipcSock,
		defaultDataDir: macOrLinuxDataDir(home, "Code"),
		defaultExtDir:  codexIDEExtDir(home, ".vscode"),
	}, nil
}

func codexIDEExtDir(home, editor string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, editor, "extensions")
}

func antigravityIDECLIPath() (string, error) {
	if runtime.GOOS == "darwin" {
		for _, p := range macAppBinCandidates("Antigravity IDE.app", "Contents/Resources/app/bin/antigravity-ide") {
			if isExecutableFile(p) {
				return p, nil
			}
		}
	}
	return lookVendor("antigravity-ide")
}

func cursorIDECLIPath() (string, error) {
	if runtime.GOOS == "darwin" {
		for _, p := range macAppBinCandidates("Cursor.app", "Contents/Resources/app/bin/cursor") {
			if isExecutableFile(p) {
				return p, nil
			}
		}
	}
	return lookVendor("cursor")
}

func macOrLinuxDataDir(home, name string) string {
	if home == "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", name)
	}
	return filepath.Join(home, ".config", name)
}

func runCodexIDESession(
	ctx context.Context, verbName string, target launch.Target, access launch.Access, plan launch.Plan, streams verb.IO,
) int {
	host, err := resolveCodexIDEHost(target.GUI)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	flags, folders, err := splitVSCodeArgs(plan.Argv[1:])
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	codexHome, cleanHome, err := prepareCodexGUIHome(target, access, plan.Env)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer cleanHome()
	tmpDir, err := os.MkdirTemp("", "claude-code-codex-ide-*")
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	env := withEnvOverrides(plan.Env, "CODEX_HOME", codexHome)
	remote := host.ipcSock != "" || strings.Contains(filepath.ToSlash(host.bin), "/remote-cli/")
	if host.ipcSock != "" && os.Getenv("VSCODE_IPC_HOOK_CLI") == "" {
		env = withEnvOverrides(env, "VSCODE_IPC_HOOK_CLI", host.ipcSock)
	}
	args, err := buildCodexIDEArgs(tmpDir, host, flags, folders, target.Routed(), remote)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	return superviseGUIProcess(ctx, verbName, host.bin, args, env, plan.Label, host.name+" window", streams)
}

func buildCodexIDEArgs(tmpDir string, host codexIDEHost, flags, folders []string, routed, remote bool) ([]string, error) {
	if remote && routed {
		return nil, errors.New("routed Codex IDE sessions require a local editor; remote VS Code cannot isolate the route")
	}
	args := make([]string, 0, len(flags)+len(folders)+6)
	if !remote {
		extDir, err := ensureCodexIDEExtensions(tmpDir, host.defaultExtDir, defaultCodexExtensionDonors(host.defaultExtDir))
		if err != nil {
			return nil, err
		}
		if !hasArgPrefix(flags, "--user-data-dir") && (routed || electronLocked(host.defaultDataDir)) {
			userDataDir, err := prepareCodexIDEUserDir(tmpDir, host.defaultDataDir)
			if err != nil {
				return nil, err
			}
			args = append(args, "--user-data-dir="+userDataDir)
		}
		if extDir != "" && !hasArgPrefix(flags, "--extensions-dir") {
			args = append(args, "--extensions-dir="+extDir)
		}
	}
	if !hasArgPrefix(flags, "--new-window") && !hasArgPrefix(flags, "-n") {
		args = append(args, "--new-window")
	}
	if !hasArgPrefix(flags, "--wait") && !hasArgPrefix(flags, "-w") {
		args = append(args, "--wait")
	}
	return append(append(args, flags...), folders...), nil
}

func defaultCodexExtensionDonors(primaryExtDir string) []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	candidates := []string{
		filepath.Join(home, ".vscode", "extensions"),
		filepath.Join(home, ".cursor", "extensions"),
		filepath.Join(home, ".antigravity-ide", "extensions"),
	}
	cleanPrimary := filepath.Clean(primaryExtDir)
	var out []string
	for _, c := range candidates {
		if filepath.Clean(c) != cleanPrimary {
			out = append(out, c)
		}
	}
	return out
}

// ensureCodexIDEExtensions reuses primaryExtDir when openai.chatgpt is present, else merges it from a donor IDE dir.
func ensureCodexIDEExtensions(tmpDir, primaryExtDir string, donorDirs []string) (string, error) {
	if findCodexExtensionEntry(primaryExtDir) != "" {
		return primaryExtDir, nil
	}
	var donorDir, donorName string
	for _, d := range donorDirs {
		if name := findCodexExtensionEntry(d); name != "" {
			donorDir, donorName = d, name
			break
		}
	}
	if donorName == "" {
		return "", errors.New("OpenAI Codex extension (openai.chatgpt) not found; install it with `code --install-extension openai.chatgpt`")
	}
	mergedDir := filepath.Join(tmpDir, "extensions")
	if err := os.MkdirAll(mergedDir, 0o700); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(primaryExtDir); err == nil {
		for _, e := range entries {
			if e.Name() == "extensions.json" {
				continue
			}
			_ = os.Symlink(filepath.Join(primaryExtDir, e.Name()), filepath.Join(mergedDir, e.Name()))
		}
	}
	if err := os.Symlink(filepath.Join(donorDir, donorName), filepath.Join(mergedDir, donorName)); err != nil {
		return "", fmt.Errorf("link Codex extension: %w", err)
	}
	if err := mergeCodexExtensionsJSON(primaryExtDir, donorDir, donorName, mergedDir); err != nil {
		return "", err
	}
	return mergedDir, nil
}

func findCodexExtensionEntry(extDir string) string {
	if extDir == "" {
		return ""
	}
	entries, err := os.ReadDir(extDir)
	if err != nil {
		return ""
	}
	var matches []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), codexExtensionPrefix) {
			matches = append(matches, e.Name())
		}
	}
	if len(matches) == 0 {
		return ""
	}
	slices.Sort(matches)
	return matches[len(matches)-1]
}

func mergeCodexExtensionsJSON(primaryDir, donorDir, donorName, mergedDir string) error {
	primary := readExtensionsManifest(filepath.Join(primaryDir, "extensions.json"))
	donor := readExtensionsManifest(filepath.Join(donorDir, "extensions.json"))
	var entry map[string]any
	for _, item := range donor {
		if extEntryMatches(item, donorName) {
			entry = item
			break
		}
	}
	if entry == nil {
		entry = map[string]any{"identifier": map[string]any{"id": codexExtensionID}}
	}
	targetPath := filepath.Join(mergedDir, donorName)
	entry["relativeLocation"] = donorName
	entry["location"] = map[string]any{
		"$mid": 1, "fsPath": targetPath, "path": filepath.ToSlash(targetPath),
		"external": (&url.URL{Scheme: "file", Path: filepath.ToSlash(targetPath)}).String(), "scheme": "file",
	}
	out := make([]map[string]any, 0, len(primary)+1)
	for _, item := range primary {
		if !extEntryMatches(item, donorName) {
			out = append(out, item)
		}
	}
	out = append(out, entry)
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(mergedDir, "extensions.json"), append(raw, '\n'), 0o600)
}

func readExtensionsManifest(path string) []map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var list []map[string]any
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list
}

func extEntryMatches(item map[string]any, donorName string) bool {
	if rel, _ := item["relativeLocation"].(string); rel == donorName {
		return true
	}
	idMap, _ := item["identifier"].(map[string]any)
	id, _ := idMap["id"].(string)
	return strings.EqualFold(id, codexExtensionID)
}

func prepareCodexIDEUserDir(tmpDir, defaultDataDir string) (string, error) {
	userDataDir := filepath.Join(tmpDir, "user-data")
	userDir := filepath.Join(userDataDir, "User")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return "", err
	}
	raw := []byte("{}\n")
	if defaultDataDir != "" {
		srcUser := filepath.Join(defaultDataDir, "User")
		for _, item := range []string{"keybindings.json", "snippets"} {
			src := filepath.Join(srcUser, item)
			if _, err := os.Stat(src); err == nil {
				_ = os.Symlink(src, filepath.Join(userDir, item))
			}
		}
		if existing, err := os.ReadFile(filepath.Join(srcUser, "settings.json")); err == nil {
			raw = existing
		}
	}
	spliced, err := vendorcfg.SpliceJSON(raw, []string{"chatgpt.openOnStartup"}, true)
	if err != nil {
		spliced = []byte("{\n  \"chatgpt.openOnStartup\": true\n}\n")
	}
	if err := os.WriteFile(filepath.Join(userDir, "settings.json"), spliced, 0o600); err != nil {
		return "", err
	}
	return userDataDir, nil
}
