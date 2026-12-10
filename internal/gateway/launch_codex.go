package gateway

import (
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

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
