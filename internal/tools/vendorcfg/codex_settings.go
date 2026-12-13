package vendorcfg

import (
	"errors"
	"maps"
	"math"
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

// codexStatusLosses lists harness statusline features with no built-in Codex item.
var codexStatusLosses = []loss.Loss{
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
		switch key {
		case "CLAUDE_CODE_DISABLE_TERMINAL_TITLE":
			enabled, err := strconv.ParseBool(str(env, key))
			if err != nil {
				losses = append(losses, codexSettingLoss("env."+key, "expected a boolean environment flag"))
				continue
			}
			if enabled {
				out["tui.terminal_title"] = []string{}
			}
		case "CLAUDE_CODE_SCROLL_SPEED":
			speed, err := strconv.ParseFloat(str(env, key), 64)
			if err != nil || math.IsNaN(speed) || math.IsInf(speed, 0) || speed <= 0 {
				losses = append(losses, codexSettingLoss("env."+key, "expected a positive finite scroll speed"))
				continue
			}
			out["tui.mouse_scroll_speed"] = speed
		default:
			losses = append(losses, codexSettingLoss("env."+key, "process environment only; no config value written"))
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

// CodexProxyAuth names a token-refresh command table under [model_providers.<Provider>.auth].
type CodexProxyAuth struct {
	Command           string
	Args              []string
	TimeoutMS         int
	RefreshIntervalMS int
}

// CodexProxyConfig names the secret-free local proxy provider spliced into $CODEX_HOME/config.toml.
type CodexProxyConfig struct {
	Provider            string
	BaseURL             string
	Model               string
	Effort              string
	CatalogPath         string
	StreamIdleTimeoutMS int
	Auth                *CodexProxyAuth // non-nil writes auth table and drops env_key; nil writes env_key and drops auth
}

type tomlEdit struct {
	path []string
	val  any
}

// SpliceCodexProxyProvider splices the secret-free loopback proxy provider into Codex config.toml in place.
func SpliceCodexProxyProvider(have []byte, cfg CodexProxyConfig) ([]byte, error) {
	cfg.Provider = strings.TrimSpace(cfg.Provider)
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.Effort = strings.TrimSpace(cfg.Effort)
	cfg.CatalogPath = strings.TrimSpace(cfg.CatalogPath)
	if cfg.Provider == "" || cfg.BaseURL == "" {
		return nil, errors.New("codex proxy config requires non-empty provider and base_url")
	}
	edits, err := codexProxyEdits(cfg)
	if err != nil {
		return nil, err
	}
	want := slices.Clone(have)
	for _, e := range edits {
		if want, err = SpliceTOML(want, e.path, e.val); err != nil {
			return nil, err
		}
	}
	return want, nil
}

func codexProxyEdits(cfg CodexProxyConfig) ([]tomlEdit, error) {
	prov := []string{"model_providers", cfg.Provider}
	edits := []tomlEdit{
		{[]string{"model_provider"}, cfg.Provider},
		{append(slices.Clone(prov), "name"), cfg.Provider},
		{append(slices.Clone(prov), "base_url"), strings.TrimRight(cfg.BaseURL, "/")},
		{append(slices.Clone(prov), "wire_api"), "responses"},
	}
	authEdits, err := codexProxyAuthEdits(prov, cfg.Auth)
	if err != nil {
		return nil, err
	}
	edits = append(edits, authEdits...)
	if cfg.StreamIdleTimeoutMS > 0 {
		edits = append(edits, tomlEdit{append(slices.Clone(prov), "stream_idle_timeout_ms"), cfg.StreamIdleTimeoutMS})
	}
	if cfg.Model != "" {
		edits = append(edits, tomlEdit{[]string{"model"}, cfg.Model})
	}
	if cfg.Effort != "" {
		edits = append(edits, tomlEdit{[]string{"model_reasoning_effort"}, cfg.Effort})
	}
	if cfg.CatalogPath != "" {
		edits = append(edits, tomlEdit{[]string{"model_catalog_json"}, cfg.CatalogPath})
	}
	return edits, nil
}

func codexProxyAuthEdits(prov []string, auth *CodexProxyAuth) ([]tomlEdit, error) {
	if auth == nil {
		return []tomlEdit{
			{append(slices.Clone(prov), "auth"), Remove{}},
			{append(slices.Clone(prov), "env_key"), "OPENAI_API_KEY"},
		}, nil
	}
	cmd := strings.TrimSpace(auth.Command)
	if cmd == "" {
		return nil, errors.New("codex proxy auth requires a non-empty command")
	}
	args := make([]any, len(auth.Args))
	for i, a := range auth.Args {
		args[i] = a
	}
	table := map[string]any{"command": cmd, "args": args}
	if auth.TimeoutMS > 0 {
		table["timeout_ms"] = auth.TimeoutMS
	}
	if auth.RefreshIntervalMS > 0 {
		table["refresh_interval_ms"] = auth.RefreshIntervalMS
	}
	return []tomlEdit{
		{append(slices.Clone(prov), "env_key"), Remove{}},
		{append(slices.Clone(prov), "auth"), table},
	}, nil
}
