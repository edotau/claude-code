package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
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
