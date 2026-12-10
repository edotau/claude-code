package scan

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

// Rule is one permission row: Tool alone covers every call of that tool, Tool(Arg) narrows it.
type Rule struct {
	Tool        string
	Arg         string
	Row         string // the row as written, cited back in the verdict
	Source      string // origin label cited in reasons, e.g. "settings.json" or "antigravity"
	ExplicitAsk bool   // true for explicit Antigravity globalPermissionGrants.ask rows preserved under auto+Turbo
}

// Lists are the parsed permission lists plus policy metadata from settings.json (and Antigravity config on gemini).
type Lists struct {
	Deny        []Rule
	Ask         []Rule
	Allow       []Rule
	Skipped     []string // rows in neither the Tool nor the Tool(arg) shape
	DefaultMode string   // settings.json permissions.defaultMode
	EnvMode     string   // settings.json env.SCAN_GATE or env.HARNESS_SCAN_GATE
}

type settingsDoc struct {
	Env         map[string]string `json:"env"`
	Permissions struct {
		DefaultMode string   `json:"defaultMode"`
		Allow       []string `json:"allow"`
		Ask         []string `json:"ask"`
		Deny        []string `json:"deny"`
	} `json:"permissions"`
}

// AntigravityPolicy holds the live permission preset and global grants read from Antigravity's config files.
type AntigravityPolicy struct {
	PermissionPreset  string
	CLIToolPermission string
	Lists             Lists
}

// IsTurbo reports whether Antigravity is configured in Turbo / always-proceed mode.
func (p AntigravityPolicy) IsTurbo() bool {
	if p.PermissionPreset != "" {
		return p.PermissionPreset == "AGENT_PERMISSION_PRESET_TURBO"
	}
	return p.CLIToolPermission == "always-proceed"
}

// Load reads the lists from one settings.json; a missing file is an empty policy and a broken one is an error.
func Load(path string) (Lists, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Lists{}, nil
	}
	if err != nil {
		return Lists{}, fmt.Errorf("read permissions: %w", err)
	}
	var doc settingsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Lists{}, fmt.Errorf("parse %s: %w", path, err)
	}
	out := Lists{
		DefaultMode: strings.TrimSpace(doc.Permissions.DefaultMode),
		EnvMode:     strings.TrimSpace(cmp.Or(doc.Env[event.ScanGateEnv], doc.Env[event.ScanGateAltEnv])),
	}
	out.Deny, out.Skipped = parseRowsFrom(doc.Permissions.Deny, out.Skipped, "settings.json permissions.deny", false)
	out.Ask, out.Skipped = parseRowsFrom(doc.Permissions.Ask, out.Skipped, "settings.json permissions.ask", false)
	out.Allow, out.Skipped = parseRowsFrom(doc.Permissions.Allow, out.Skipped, "settings.json permissions.allow", false)
	return out, nil
}

// LoadAntigravityPolicy reads ~/.gemini/config/config.json and ~/.gemini/antigravity-cli/settings.json; fails open.
func LoadAntigravityPolicy(geminiConfigPath, agyCLISettingsPath string) AntigravityPolicy {
	var out AntigravityPolicy
	if raw, err := os.ReadFile(geminiConfigPath); err == nil {
		var doc struct {
			UserSettings struct {
				PermissionPreset       string `json:"permissionPreset"`
				GlobalPermissionGrants struct {
					Allow []string `json:"allow"`
					Ask   []string `json:"ask"`
					Deny  []string `json:"deny"`
				} `json:"globalPermissionGrants"`
			} `json:"userSettings"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			us := doc.UserSettings
			out.PermissionPreset = strings.TrimSpace(us.PermissionPreset)
			g := us.GlobalPermissionGrants
			out.Lists.Deny, out.Lists.Skipped = parseRowsFrom(g.Deny, out.Lists.Skipped, "antigravity globalPermissionGrants.deny", false)
			out.Lists.Ask, out.Lists.Skipped = parseRowsFrom(g.Ask, out.Lists.Skipped, "antigravity globalPermissionGrants.ask", true)
			out.Lists.Allow, out.Lists.Skipped = parseRowsFrom(g.Allow, out.Lists.Skipped, "antigravity globalPermissionGrants.allow", false)
		}
	}
	if raw, err := os.ReadFile(agyCLISettingsPath); err == nil {
		var cliDoc struct {
			ToolPermission string `json:"toolPermission"`
		}
		if json.Unmarshal(raw, &cliDoc) == nil {
			out.CLIToolPermission = strings.TrimSpace(cliDoc.ToolPermission)
		}
	}
	return out
}

// MergeLists concatenates extra permission lists onto base while preserving base metadata.
func MergeLists(base, extra Lists) Lists {
	return Lists{
		Deny:        slices.Concat(base.Deny, extra.Deny),
		Ask:         slices.Concat(base.Ask, extra.Ask),
		Allow:       slices.Concat(base.Allow, extra.Allow),
		Skipped:     slices.Concat(base.Skipped, extra.Skipped),
		DefaultMode: base.DefaultMode,
		EnvMode:     base.EnvMode,
	}
}

func parseRows(rows, skipped []string) ([]Rule, []string) {
	return parseRowsFrom(rows, skipped, "", false)
}

func parseRowsFrom(rows, skipped []string, src string, explicitAsk bool) ([]Rule, []string) {
	rules := make([]Rule, 0, len(rows))
	for _, row := range rows {
		rule, ok := ParseRule(row)
		if !ok {
			skipped = append(skipped, row)
			continue
		}
		rule.Source = src
		rule.ExplicitAsk = explicitAsk
		rules = append(rules, rule)
	}
	return rules, skipped
}

// ParseRule reads "Tool" or "Tool(arg)"; ok is false for a row in neither shape.
func ParseRule(row string) (Rule, bool) {
	text := strings.TrimSpace(row)
	tool, rest, hasArg := strings.Cut(text, "(")
	if tool == "" || strings.ContainsAny(tool, " \t)") {
		return Rule{}, false
	}
	if !hasArg {
		return Rule{Tool: tool, Row: text}, true
	}
	arg, ok := strings.CutSuffix(rest, ")")
	if !ok {
		return Rule{}, false
	}
	return Rule{Tool: tool, Arg: strings.TrimSpace(arg), Row: text}, true
}
