package vendorcfg

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
)

// copilotSettingsGaps are settings.json keys with no $COPILOT_HOME/settings.json equivalent, or owned elsewhere.
var copilotSettingsGaps = []note{
	{"outputStyle", "copilot has no output style setting"},
	{"tui", "copilot has no fullscreen renderer setting"},
	{"spinnerTipsEnabled", "copilot has no tips setting"},
	{"enabledPlugins", "mods need Claude Code's function-hook module"},
	{"theme", "written by claude-code configure theme"},
	{"hooks", "copilot hooks live in $COPILOT_HOME/hooks/*.json"},
	{"permissions", "projected as launch flags, not settings"},
}

// MapClaudeToCopilotSettings maps settings.json onto Copilot settings keys; unmapped source keys come back as losses.
// binPath is the installed claude-code binary that renders statusLine.
func MapClaudeToCopilotSettings(claudeSettingsJSON []byte, binPath string) (map[string]any, []loss.Loss) {
	src, err := decodeClaudeSettings(claudeSettingsJSON)
	if err != nil {
		return nil, []loss.Loss{{Vendor: "copilot", Path: "settings.json", Kind: loss.Dropped, Detail: err.Error()}}
	}
	out := map[string]any{}
	if env := ExtractHarnessEnv(claudeSettingsJSON); len(env) > 0 {
		out["env"] = env
	}
	if copilotTruthyEnv(stringMap(src["env"])["CLAUDE_CODE_DISABLE_TERMINAL_TITLE"]) {
		out["updateTerminalTitle"] = false
	}
	if boolTrue(src["inputNeededNotifEnabled"]) || boolTrue(src["agentPushNotifEnabled"]) {
		out["notifications"] = true
	}
	if effort := strings.ToLower(strings.TrimSpace(str(src, "effortLevel"))); slices.Contains(
		[]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, effort,
	) {
		out["effortLevel"] = effort
	}
	if sl, ok := src["statusLine"].(map[string]any); ok && binPath != "" {
		line := map[string]any{"type": "command", "command": binPath + " statusline"}
		if pad, ok := sl["padding"].(float64); ok && pad > 0 {
			line["padding"] = int(pad)
		}
		out["statusLine"] = line
	}
	var items []loss.Loss
	for _, gap := range copilotSettingsGaps {
		if _, set := src[gap.field]; set {
			items = append(items, loss.Loss{Vendor: "copilot", Path: gap.field, Kind: loss.Dropped, Detail: gap.detail})
		}
	}
	return out, items
}

// SpliceCopilotSettings sets each mapped key in a JSONC settings file; comments, other keys and other env names stay.
func SpliceCopilotSettings(have []byte, mapped map[string]any) ([]byte, error) {
	out := have
	if len(strings.TrimSpace(string(out))) == 0 {
		out = []byte("{}\n")
	}
	var err error
	for _, key := range slices.Sorted(maps.Keys(mapped)) {
		if line, ok := mapped[key].(map[string]any); ok && key == "statusLine" {
			if out, err = spliceCopilotStatusLine(out, line); err != nil {
				return nil, err
			}
			continue
		}
		env, isEnv := mapped[key].(map[string]string)
		if !isEnv {
			if out, err = SpliceJSON(out, []string{key}, mapped[key]); err != nil {
				return nil, err
			}
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(env)) {
			if out, err = SpliceJSON(out, []string{key, name}, env[name]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// spliceCopilotStatusLine sets statusLine fields one by one and keeps a command that is not a claude-code statusline.
func spliceCopilotStatusLine(doc []byte, line map[string]any) ([]byte, error) {
	var have struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	_ = json.Unmarshal(StripJSONC(doc), &have)
	foreign := have.StatusLine.Command != "" && !strings.HasSuffix(strings.TrimSpace(have.StatusLine.Command), "claude-code statusline")
	var err error
	for _, name := range slices.Sorted(maps.Keys(line)) {
		if foreign && name != "type" {
			continue
		}
		if doc, err = SpliceJSON(doc, []string{"statusLine", name}, line[name]); err != nil {
			return nil, err
		}
	}
	return doc, nil
}
