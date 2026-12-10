package vendorcfg

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
)

// CodexOverlay owns UI keys only; credentials and permissions use their separate launch planes.
type CodexOverlay struct {
	Keys map[string]any
}

func MapClaudeToCodexOverlay(claudeSettingsJSON []byte) (CodexOverlay, []loss.Loss) {
	o := CodexOverlay{Keys: map[string]any{}}
	src, err := decodeClaudeSettings(claudeSettingsJSON)
	if err != nil {
		return o, []loss.Loss{codexSettingLoss("settings.json", "invalid settings JSON")}
	}
	var losses []loss.Loss
	for _, key := range slices.Sorted(maps.Keys(src)) {
		if key == "env" {
			losses = append(losses, mapCodexUIEnv(obj(src, key), o.Keys)...)
			continue
		}
		if key == "statusLine" {
			o.Keys["tui.status_line"] = slices.Clone(codexStatusItems)
			losses = append(losses, codexStatusLosses...)
			continue
		}
		if !mapCodexUIKey(key, src[key], o.Keys) {
			losses = append(losses, codexSettingLoss(key, "no Codex UI equivalent; other planes remain separate"))
		}
	}
	mapCodexNotifications(src, o.Keys)
	return o, losses
}

// codexStatusItems maps the harness bar cells (path, model, ctx bar, tokens/size, 7d) onto Codex 0.166.0 item ids.
var codexStatusItems = []string{
	"current-dir", "model-with-reasoning", "context-used", "used-tokens", "context-window-size", "weekly-limit",
}

// codexStatusLosses lists harness cells with no built-in Codex item; the profile item shows Codex's own profile.
var codexStatusLosses = []loss.Loss{
	codexSettingLoss("statusLine.profile", "no Codex item shows the harness profile name"),
	codexSettingLoss("statusLine.command", "tui.status_line takes built-in item ids only; no command hook"),
}

func mapCodexUIKey(key string, value any, out map[string]any) bool {
	b, isBool := value.(bool)
	switch key {
	case "tui":
		s, _ := value.(string)
		switch s {
		case "fullscreen":
			out["tui.alternate_screen"] = "always"
		case "auto", "always", "never":
			out["tui.alternate_screen"] = s
		default:
			return false
		}
		return true
	case "spinnerTipsEnabled":
		if isBool {
			out["tui.show_tooltips"] = b
		}
	case "prefersReducedMotion":
		if isBool {
			out["tui.animations"] = !b
		}
	case "inputNeededNotifEnabled", "agentPushNotifEnabled":
	default:
		return false
	}
	return isBool
}

func mapCodexUIEnv(env map[string]any, out map[string]any) []loss.Loss {
	var losses []loss.Loss
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if key != "CLAUDE_CODE_NO_FLICKER" && key != "CLAUDE_CODE_DISABLE_TERMINAL_TITLE" {
			losses = append(losses, codexSettingLoss("env."+key, "process environment only; no config value written"))
			continue
		}
		enabled, err := strconv.ParseBool(str(env, key))
		if err != nil {
			losses = append(losses, codexSettingLoss("env."+key, "expected a boolean environment flag"))
			continue
		}
		if !enabled {
			continue
		}
		if key == "CLAUDE_CODE_NO_FLICKER" {
			out["tui.alternate_screen"] = "always"
		} else {
			out["tui.terminal_title"] = []string{}
		}
	}
	return losses
}

func mapCodexNotifications(src map[string]any, out map[string]any) {
	input, hasInput := src["inputNeededNotifEnabled"].(bool)
	push, hasPush := src["agentPushNotifEnabled"].(bool)
	if !hasInput && !hasPush {
		return
	}
	// An omitted toggle retains Codex's enabled default for that event.
	input, push = input || !hasInput, push || !hasPush
	if input == push {
		out["tui.notifications"] = input
	} else if input {
		out["tui.notifications"] = []string{"approval-requested"}
	} else {
		out["tui.notifications"] = []string{"agent-turn-complete"}
	}
}

func codexSettingLoss(path, detail string) loss.Loss {
	return loss.Loss{Vendor: "codex", Path: path, Kind: loss.Dropped, Detail: detail}
}

func (o CodexOverlay) Overrides() []string {
	var pairs []string
	for _, key := range slices.Sorted(maps.Keys(o.Keys)) {
		if value, err := tomlInline(o.Keys[key]); err == nil {
			pairs = append(pairs, key+"="+value)
		}
	}
	return pairs
}

func SpliceCodexBaseline(have []byte, o CodexOverlay) ([]byte, error) {
	want := slices.Clone(have)
	for _, key := range slices.Sorted(maps.Keys(o.Keys)) {
		var err error
		want, err = SpliceTOML(want, strings.Split(key, "."), o.Keys[key])
		if err != nil {
			return nil, err
		}
	}
	return want, nil
}
