// Package scan gives a tool call its one verdict, from named gates; auto is the default gate.
//
// Full deny is the owner's settings.json rows (plus Antigravity globalPermissionGrants on gemini)
// plus the list compiled into the binary (assets settings/deny.json).
package scan

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// DefaultGate is the default auto gate: enforces denies while following the host preset (e.g. Turbo) on asks.
const DefaultGate = string(event.ScanGateAuto)

// Named gate identifiers reported in PermissionDecision.Gate.
const (
	ClassicGate = "default-gate"
	StrictGate  = "strict-gate"
	OffGate     = string(event.ScanGateOff)
)

// Options configures the permission source for one config directory and calling agent.
type Options struct {
	ConfigDir          string
	Agent              string              // CLAUDE_CODE_HOOK_AGENT ("claude", "gemini", "codex", "copilot", "opencode")
	Mode               event.ScanGateMode  // optional explicit mode override; empty reads env then settings.json
	GeminiConfigPath   string              // optional override for ~/.gemini/config/config.json (tests)
	AgyCLISettingsPath string              // optional override for ~/.gemini/antigravity-cli/settings.json (tests)
	CopilotHome        string              // optional override for $COPILOT_HOME (tests)
	CodexHome          string              // optional override for $CODEX_HOME (tests)
	OpencodeConfigDir  string              // optional override for $OPENCODE_CONFIG_DIR (tests)
	Getenv             func(string) string // defaults to os.Getenv
}

// check is a rule built into scan and named by a compiled entry; it returns its verdict and why, or "" for no say.
type check func(s *source, in event.HookInput, c call) (event.PermissionVerdict, string)

var checks = map[string]check{
	"ai-attribution-comment": (*source).attributionCheck,
	"stray-comment":          (*source).commentCheck,
	"restriction-guard":      (*source).guardCheck,
	"tmp":                    (*source).tmpCheck,
}

// item is one compiled entry made ready to apply: its rows parsed, or its check resolved.
type item struct {
	id    string
	rules []Rule
	check check
}

type source struct {
	configDir          string
	agent              string
	mode               event.ScanGateMode
	geminiConfigPath   string
	agyCLISettingsPath string
	copilotHome        string
	codexHome          string
	opencodeConfigDir  string
	getenv             func(string) string
	items              []item
	err                error // why the compiled list could not be used; every scan reports it and gives no verdict
}

// New returns the permission source for one config directory, with the compiled list made ready.
func New(opts Options) event.HookScanner {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	s := &source{
		configDir:          opts.ConfigDir,
		agent:              opts.Agent,
		mode:               opts.Mode,
		geminiConfigPath:   opts.GeminiConfigPath,
		agyCLISettingsPath: opts.AgyCLISettingsPath,
		copilotHome:        opts.CopilotHome,
		codexHome:          opts.CodexHome,
		opencodeConfigDir:  opts.OpencodeConfigDir,
		getenv:             getenv,
	}
	list, err := CompiledList()
	if err != nil {
		s.err = err
		return s
	}
	for _, e := range slices.Concat(list.Deny, list.Allow) {
		it := item{id: e.ID, check: checks[e.Check]}
		var skipped []string
		it.rules, skipped = parseRows(e.Rows, nil)
		if len(skipped) > 0 {
			s.err = fmt.Errorf("compiled deny list: entry %q: unreadable row %q", e.ID, skipped[0])
			return s
		}
		s.items = append(s.items, it)
	}
	return s
}

func (s *source) Name() string { return "scan" }

// Scan evaluates the active gate mode (SCAN_GATE=auto|on|strict|off); off returns a zero verdict immediately.
func (s *source) Scan(_ context.Context, in event.HookInput) (event.PermissionDecision, error) {
	if s.err != nil {
		return event.PermissionDecision{}, s.err
	}
	if early, ok := s.explicitMode(); ok && early == event.ScanGateOff {
		return event.PermissionDecision{Schema: event.PermissionSchema, Gate: OffGate}, nil
	}
	raw, err := assets.EffectiveSettings(s.configDir)
	if err != nil {
		return event.PermissionDecision{}, fmt.Errorf("read permissions: %w", err)
	}
	lists, err := Load(raw)
	if err != nil {
		return event.PermissionDecision{}, err
	}
	mode := s.resolveMode(lists.EnvMode)
	if mode == event.ScanGateOff {
		return event.PermissionDecision{Schema: event.PermissionSchema, Gate: OffGate}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return event.PermissionDecision{}, err
	}
	vp := s.loadVendorPolicy(home)
	lists = MergeLists(lists, vp.Lists)
	out, explicitAsk := s.decide(in, callOf(in, home, s.configDir), lists)
	return finalizeDecision(out, mode, s.isBypassPreset(in, lists, vp), explicitAsk, lists.Skipped), nil
}

func (s *source) loadVendorPolicy(home string) VendorPolicy {
	switch s.agent {
	case "gemini":
		cfgPath := cmp.Or(s.geminiConfigPath, filepath.Join(home, ".gemini", "config", "config.json"))
		cliPath := cmp.Or(s.agyCLISettingsPath, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
		agy := LoadAntigravityPolicy(cfgPath, cliPath)
		return VendorPolicy{Bypass: agy.IsTurbo(), Lists: agy.Lists}
	case "copilot":
		return LoadCopilotPolicy(cmp.Or(s.copilotHome, paths.CopilotHome()), s.getenv)
	case "codex":
		return LoadCodexPolicy(cmp.Or(s.codexHome, paths.CodexHome()))
	case "opencode":
		return LoadOpencodePolicy(cmp.Or(s.opencodeConfigDir, paths.OpencodeConfigDir()), s.getenv)
	default:
		return VendorPolicy{}
	}
}

func (s *source) explicitMode() (event.ScanGateMode, bool) {
	if s.mode != "" {
		if m, ok := s.mode.Normalize(); ok {
			return m, true
		}
	}
	for _, key := range []string{event.ScanGateEnv, event.ScanGateAltEnv} {
		if raw := s.getenv(key); raw != "" {
			if m, ok := event.ScanGateMode(raw).Normalize(); ok {
				return m, true
			}
		}
	}
	return "", false
}

func (s *source) resolveMode(settingsEnvMode string) event.ScanGateMode {
	if m, ok := s.explicitMode(); ok {
		return m
	}
	if settingsEnvMode != "" {
		if m, ok := event.ScanGateMode(settingsEnvMode).Normalize(); ok {
			return m
		}
	}
	return event.ScanGateAuto
}

func (s *source) isBypassPreset(in event.HookInput, lists Lists, vp VendorPolicy) bool {
	switch in.PermissionMode {
	case "bypassPermissions", "dontAsk":
		return true
	}
	switch lists.DefaultMode {
	case "bypassPermissions", "dontAsk":
		return true
	}
	return vp.Bypass
}

func gateNameFor(mode event.ScanGateMode) string {
	switch mode {
	case event.ScanGateOn:
		return ClassicGate
	case event.ScanGateStrict:
		return StrictGate
	case event.ScanGateOff:
		return OffGate
	default:
		return DefaultGate
	}
}

func finalizeDecision(
	out event.PermissionDecision, mode event.ScanGateMode, bypassAsk, explicitAsk bool, skipped []string,
) event.PermissionDecision {
	if mode == event.ScanGateAuto && out.Verdict == event.VerdictAsk && bypassAsk && !explicitAsk {
		out = verdict(event.VerdictAllow, "", "")
	}
	if mode == event.ScanGateStrict && out.Verdict == event.VerdictAsk {
		out.ForceAsk = true
	}
	gate := gateNameFor(mode)
	if out.Reason != "" {
		out.Reason = gate + ": " + out.Reason
	}
	out.Schema, out.Gate, out.Skipped = event.PermissionSchema, gate, skipped
	return out
}

func verdict(v event.PermissionVerdict, rule, reason string) event.PermissionDecision {
	return event.PermissionDecision{Verdict: v, Rule: rule, Reason: reason}
}

// decide takes the first deny (compiled rows, policy rows, checks), then a compiled allow, then the first ask.
func (s *source) decide(in event.HookInput, c call, lists Lists) (event.PermissionDecision, bool) {
	for _, it := range s.items {
		if r, ok := c.firstFor(event.VerdictDeny, it.rules); ok {
			return verdict(event.VerdictDeny, it.id, "compiled deny "+it.id+": "+r.Row), false
		}
	}
	if r, ok := c.firstFor(event.VerdictDeny, lists.Deny); ok {
		return verdict(event.VerdictDeny, r.Row, cmp.Or(r.Source, "settings.json permissions.deny")+": "+r.Row), false
	}
	var allow, ask event.PermissionDecision
	for _, it := range s.items {
		if it.check == nil {
			continue
		}
		switch v, why := it.check(s, in, c); {
		case v == event.VerdictDeny:
			return verdict(v, it.id, it.id+": "+why), false
		case v == event.VerdictAllow && allow.Verdict == "":
			allow = verdict(v, it.id, it.id+": "+why)
			allow.Explicit = true
		case v == event.VerdictAsk && ask.Verdict == "":
			ask = verdict(v, it.id, it.id+": "+why)
		}
	}
	if allow.Verdict != "" {
		return allow, false
	}
	if r, ok := c.firstFor(event.VerdictAsk, lists.Ask); ok && r.ExplicitAsk {
		return verdict(event.VerdictAsk, r.Row, cmp.Or(r.Source, "antigravity globalPermissionGrants.ask")+": "+r.Row), true
	}
	if ask.Verdict != "" {
		return ask, false
	}
	if r, ok := c.firstFor(event.VerdictAsk, lists.Ask); ok {
		return verdict(event.VerdictAsk, r.Row, cmp.Or(r.Source, "settings.json permissions.ask")+": "+r.Row), r.ExplicitAsk
	}
	if r, ok := c.firstFor(event.VerdictAllow, lists.Allow); ok {
		return verdict(event.VerdictAllow, r.Row, cmp.Or(r.Source, "settings.json permissions.allow")+": "+r.Row), false
	}
	return verdict(event.VerdictAllow, "", ""), false
}
