package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	"github.com/edotau/claude-code/internal/verb"
)

// vendorLauncher is how one vendor's bin shim (`<verb> --launcher`) re-enters the launcher.
type vendorLauncher struct {
	agent      route.AgentID
	bin        string   // native binary name
	native     []string // subcommands that manage the CLI and start no model session: passed straight through
	boolFlags  []string // global flags that may precede a subcommand and take no value
	valueFlags []string // global flags that may precede a subcommand and take one value
	parse      bool     // read the launcher's own flags; false leaves every argument to the vendor CLI
	usePin     bool     // a bare launch runs on the agent's pin; false keeps the vendor's own login
}

// vendorLaunchers are the shims `claude-code agents sync` installs, keyed by launcher verb.
var vendorLaunchers = map[string]vendorLauncher{
	"agy": {
		agent: route.AgentGemini, bin: "agy", parse: true, usePin: true,
		native: []string{"acp", "agent", "agents", "changelog", "conversations", "help", "install",
			"mcp", "mic-serve", "models", "plugin", "plugins", "remote-control", "update", "usage"},
		boolFlags: []string{"--debug", "-d", "--verbose"}, valueFlags: []string{"--workspace", "--config-dir"},
	},
	"codex": {
		agent: route.AgentCodex, bin: "codex", usePin: true, // -p is codex's own config profile, so nothing is parsed
		native: []string{"a", "agents", "app", "app-server", "apply", "archive", "cloud", "completion", "debug",
			"delete", "doctor", "exec-server", "features", "help", "login", "logout", "mcp", "migrate-nfs-db",
			"migrate-rollouts", "plugin", "queue", "remote-control", "sandbox", "unarchive", "update"},
		boolFlags: []string{"--oss", "--search", "--strict-config", "--no-alt-screen", "--no-daemon", "--worktree"},
		valueFlags: []string{"-c", "--config", "--enable", "--disable", "-m", "--model", "-p", "--profile",
			"-s", "--sandbox", "-a", "--ask-for-approval", "-C", "--cd", "--add-dir", "-i", "--image",
			"--remote", "--remote-auth-token-env", "--local-provider"},
	},
	"opencode": {
		agent: route.AgentOpencode, bin: "opencode", // a bare opencode stays on its own login and shared service
		native: []string{"acp", "api", "auth", "debug", "machine", "mcp", "mini", "models", "pair", "plugin", "reload",
			"run", "serve", "service", "session", "stats", "uninstall", "update", "upgrade"},
		boolFlags:  []string{"--print-logs", "--standalone", "--wizard"},
		valueFlags: []string{"--log-level", "--server", "--completions"},
	},
	"copilot": {
		agent: route.AgentCopilot, bin: "copilot", // -p is copilot's --prompt; a bare copilot stays on its own login
		native: []string{"app", "completion", "config", "help", "init", "instruction", "login", "lsp", "mcp",
			"memories", "plugin", "sandbox", "sessions", "skill", "update", "version", "workflow"},
	},
}

// runVendorLauncher handles a bin shim: native subcommands pass through, anything else launches with the overlays.
func runVendorLauncher(ctx context.Context, name string, v vendorLauncher, args []string, streams verb.IO) int {
	native, args := takeNative(v.bin, args)
	if isNativeSubcommand(v, args) {
		return execNative(v.bin, native, args, streams)
	}
	lf := launchFlags{rest: args}
	if v.parse {
		parsed, help, err := parseLaunchArgs(args)
		if help {
			return execNative(v.bin, native, args, streams)
		}
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code %s: %v\n", name, err)
			return verb.ExitUsage
		}
		if err := checkLaunchGUI(v.agent, parsed); err != nil {
			fmt.Fprintf(streams.Err, "claude-code %s: %v\n", name, err)
			return verb.ExitUsage
		}
		lf = parsed
	}
	lf.nativeBin = native
	lf.usePin = v.usePin
	return runLaunchOrDetach(ctx, name, v.agent, lf, args, streams)
}

// takeNative splits off a leading absolute path to the vendor binary, as a process wrapper passes it.
func takeNative(bin string, args []string) (string, []string) {
	if len(args) == 0 || !filepath.IsAbs(args[0]) || strings.TrimSuffix(filepath.Base(args[0]), ".exe") != bin {
		return "", args
	}
	shimDir := filepath.Clean(filepath.Join(paths.ConfigDir(), "bin"))
	if filepath.Clean(filepath.Dir(args[0])) == shimDir {
		return "", args
	}
	if real, err := filepath.EvalSymlinks(args[0]); err == nil && filepath.Clean(filepath.Dir(real)) == shimDir {
		return "", args
	}
	fi, err := os.Stat(args[0])
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return "", args
	}
	return args[0], args[1:]
}

// isNativeSubcommand reports a help or version flag, or a management subcommand after the vendor's global flags.
func isNativeSubcommand(v vendorLauncher, args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "--version", "-v", "-V", "--help", "-h":
		return true
	}
	for i := 0; i < len(args); i++ {
		name, _, hasVal := strings.Cut(args[i], "=")
		switch {
		case slices.Contains(v.boolFlags, name):
			continue
		case slices.Contains(v.valueFlags, name):
			if !hasVal {
				i++
			}
		default:
			return slices.Contains(v.native, args[i])
		}
	}
	return false
}

func execNative(bin, native string, args []string, streams verb.IO) int {
	if native == "" {
		var err error
		if native, err = lookVendor(bin); err != nil {
			return verb.FailRuntime(streams, bin, fmt.Errorf("vendor CLI %q not found on PATH", bin))
		}
	}
	argv := append([]string{native}, args...)
	return verb.FailRuntime(streams, bin, syscall.Exec(native, argv, os.Environ()))
}

// ownLoginOpencodeFlags refuses --model and --effort on opencode's own login: its root command takes neither.
func ownLoginOpencodeFlags(ctx context.Context, agent route.AgentID, lf launchFlags) error {
	routed := lf.provider != "" || lf.profile != "" || lf.auth != "" || lf.account != "" || lf.oauth || lf.apiKey
	if agent != route.AgentOpencode || routed || (lf.model == "" && lf.effort == "") ||
		hasDatabricksPin(ctx, agent, lf.vaultPath) {
		return nil
	}
	return errors.New("--model and --effort need a route on opencode: add --provider or --profile, " +
		"or pick the model with /models in the TUI")
}

// loadHarnessEnv merges the state/certs CA variables, non-Claude settings.json env defaults, vault env entries (later
// wins) and the corporate proxy where it resolves; the caller's own environment still overrides every one of them.
func loadHarnessEnv(ctx context.Context, vaultPath string) []string {
	merged := caEnv()
	if merged == nil {
		merged = map[string]string{}
	}
	if raw, err := assets.LayeredSettings(paths.ConfigDir()); err == nil {
		maps.Copy(merged, vendorcfg.ExtractHarnessEnv(raw))
	}
	if snap, err := loadOverlaySnapshot(ctx, vaultPath); err == nil && len(snap.env) > 0 {
		for k, v := range snap.env {
			if strings.TrimSpace(k) != "" && v != "" {
				merged[k] = v
			}
		}
		for k, v := range corpProxyEnv(ctx, snap.env) {
			if _, set := merged[k]; !set { // an explicit proxy variable in settings or the vault wins
				merged[k] = v
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	out := make([]string, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		out = append(out, k+"="+merged[k])
	}
	return out
}

// loadVendorSettings is the settings JSON a launch hands the vendor: agy's --settings overlay, or the cli.json keys
// opencode's own file leaves unset; "" for an agent with no such channel.
func loadVendorSettings(agent route.AgentID) string {
	switch agent {
	case route.AgentGemini:
		return loadAgySettings()
	case route.AgentOpencode:
		return loadOpencodeCLISettings()
	}
	return ""
}

// loadOpencodeCLISettings maps settings.json and the harness theme, minus what the owner's cli.json already sets.
func loadOpencodeCLISettings() string {
	cfgDir := paths.ConfigDir()
	raw, err := assets.LayeredSettings(cfgDir)
	if err != nil {
		return ""
	}
	theme, _ := os.ReadFile(filepath.Join(cfgDir, "theme", "opencode.json"))
	cli, _ := os.ReadFile(filepath.Join(paths.OpencodeConfigDir(), "cli.json"))
	unset := vendorcfg.OpencodeCLIUnset(vendorcfg.MapClaudeToOpencodeCLI(raw, theme), cli)
	if len(unset) == 0 {
		return ""
	}
	unset["$schema"] = "https://opencode.ai/v2/cli.json"
	encoded, err := json.Marshal(unset)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// loadAgySettings maps settings.json and Antigravity's preset into compact JSON for `agy --settings`.
func loadAgySettings() string {
	cfgDir := paths.ConfigDir()
	raw, err := assets.LayeredSettings(cfgDir)
	if err != nil {
		return ""
	}
	home, _ := os.UserHomeDir()
	bin := filepath.Join(cfgDir, "bin", "claude-code")
	mapped, err := vendorcfg.MapClaudeToAgySettings(raw, home, bin)
	if err != nil || len(mapped) == 0 {
		return ""
	}
	if home != "" {
		if appRaw, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "config.json")); err == nil {
			if app, ok := vendorcfg.ReadAgyAppSettings(appRaw); ok {
				vendorcfg.ApplyAgyAppPreset(mapped, app, true)
			}
		}
	}
	vendorcfg.CompactAgyOverlay(mapped)
	encoded, err := json.Marshal(mapped)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// warmProxyBackground starts the loopback proxy daemon detached without blocking direct interactive launches (D2).
func warmProxyBackground() {
	if _, err := os.Stat(DefaultVaultPath("")); err != nil {
		return
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if st, err := (proxyController{}).lifecycle().Status(shortCtx); err == nil && st.Healthy {
		return
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	cmd := exec.Command(exe, "gateway", "proxy", "--start")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	proc.PrepareDetached(cmd)
	_ = cmd.Start()
}
