package vendorcfg

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

// CopilotAppSettings holds the live permission mode and URL lists from $COPILOT_HOME/settings.json.
type CopilotAppSettings struct {
	DefaultPermissionMode string
	DisableBypass         bool
	AllowedURLs           []string
	DeniedURLs            []string
	AllowAllEnv           bool
}

// IsAllowAll reports whether Copilot is configured in allow-all (bypass) mode and managed policy allows it.
func (s CopilotAppSettings) IsAllowAll() bool {
	if s.DisableBypass {
		return false
	}
	return s.AllowAllEnv || strings.EqualFold(s.DefaultPermissionMode, "allow-all")
}

// ReadCopilotAppSettings decodes permission settings from $COPILOT_HOME/settings.json and COPILOT_ALLOW_ALL.
func ReadCopilotAppSettings(raw []byte, allowAllEnv string) (CopilotAppSettings, bool) {
	out := CopilotAppSettings{AllowAllEnv: copilotTruthyEnv(allowAllEnv)}
	if len(raw) > 0 {
		var doc map[string]any
		if json.Unmarshal(StripJSONC(raw), &doc) == nil {
			out.DefaultPermissionMode = strings.TrimSpace(str(doc, "defaultPermissionMode"))
			out.AllowedURLs = stringList(doc["allowedUrls"])
			out.DeniedURLs = stringList(doc["deniedUrls"])
			out.DisableBypass = parseCopilotDisableBypass(obj(doc, "permissions")["disableBypassPermissionsMode"])
		}
	}
	has := out.DefaultPermissionMode != "" || out.DisableBypass || out.AllowAllEnv ||
		len(out.AllowedURLs) > 0 || len(out.DeniedURLs) > 0
	return out, has
}

func copilotTruthyEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on", "y":
		return true
	}
	return false
}

func parseCopilotDisableBypass(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if s, ok := v.(string); ok {
		low := strings.ToLower(strings.TrimSpace(s))
		return low == "disable" || low == "true"
	}
	return false
}

// MapClaudeToCopilotFlags translates Claude settings.json permissions into Copilot CLI permission flags.
func MapClaudeToCopilotFlags(
	claudeJSON []byte, app CopilotAppSettings, home string, passthrough []string, denyOnly bool,
) ([]string, error) {
	src, err := decodeClaudeSettings(claudeJSON)
	if err != nil {
		return nil, err
	}
	perms := obj(src, "permissions")
	flags := translateCopilotFlags(stringList(perms["deny"]), "--deny-tool", "--deny-url", "", home)
	if denyOnly || app.IsAllowAll() || hasAnyFlag(passthrough, "--allow-all", "--yolo") {
		return flags, nil
	}
	if strings.EqualFold(str(perms, "defaultMode"), "bypassPermissions") && !app.DisableBypass {
		return append(flags, "--allow-all"), nil
	}
	allow := translateCopilotFlags(stringList(perms["allow"]), "--allow-tool", "--allow-url", "--allow-all-urls", home)
	if !containsFlagPair(allow, "--allow-tool", "harness") {
		allow = append(allow, "--allow-tool", "harness")
	}
	return append(flags, allow...), nil
}

// SpliceCopilotSafetyBaseline sets includeCoAuthoredBy=false and merges denied URLs without touching user keys.
func SpliceCopilotSafetyBaseline(existingJSON, claudeJSON []byte) ([]byte, error) {
	base := existingJSON
	if len(strings.TrimSpace(string(base))) == 0 {
		base = []byte("{}\n")
	}
	src, err := decodeClaudeSettings(claudeJSON)
	if err != nil {
		return nil, err
	}
	out, err := SpliceJSON(base, []string{"includeCoAuthoredBy"}, false)
	if err != nil {
		return nil, err
	}
	deniedURLs := extractClaudeDenyURLs(stringList(obj(src, "permissions")["deny"]))
	if len(deniedURLs) == 0 {
		return out, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(StripJSONC(out), &doc); err != nil {
		return nil, err
	}
	merged := stringList(doc["deniedUrls"])
	changed := false
	for _, u := range deniedURLs {
		if !slices.Contains(merged, u) {
			merged = append(merged, u)
			changed = true
		}
	}
	if !changed {
		return out, nil
	}
	return SpliceJSON(out, []string{"deniedUrls"}, merged)
}

func decodeClaudeSettings(raw []byte) (map[string]any, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func translateCopilotFlags(rows []string, toolFlag, urlFlag, allURLFlag, home string) []string {
	var flags []string
	for _, raw := range rows {
		flagName, val := translateCopilotRule(raw, toolFlag, urlFlag, allURLFlag, home)
		if flagName == "" {
			continue
		}
		if val == "" {
			if !slices.Contains(flags, flagName) {
				flags = append(flags, flagName)
			}
			continue
		}
		if !containsFlagPair(flags, flagName, val) {
			flags = append(flags, flagName, val)
		}
	}
	return flags
}

func translateCopilotRule(row, toolFlag, urlFlag, allURLFlag, home string) (string, string) {
	r := strings.TrimSpace(row)
	switch r {
	case "Edit", "Write":
		return toolFlag, "write"
	case "Read":
		return toolFlag, "read"
	case "WebFetch":
		return allURLFlag, ""
	}
	if strings.HasPrefix(r, "mcp__") {
		srv, tool, ok := strings.Cut(strings.TrimPrefix(r, "mcp__"), "__")
		if !ok || srv == "" {
			return "", ""
		}
		if tool == "" || tool == "*" {
			return toolFlag, srv
		}
		return toolFlag, srv + "(" + tool + ")"
	}
	tool, rest, ok := strings.Cut(r, "(")
	if !ok || !strings.HasSuffix(rest, ")") {
		return "", ""
	}
	arg := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
	switch tool {
	case "Bash":
		target := copilotShellTarget(arg)
		if target == "" {
			return "", ""
		}
		return toolFlag, "shell(" + target + ")"
	case "Edit", "Write":
		return toolFlag, "write(" + expandUserPath(arg, home) + ")"
	case "Read":
		return toolFlag, "read(" + expandUserPath(arg, home) + ")"
	case "WebFetch":
		if arg == "" {
			return allURLFlag, ""
		}
		return urlFlag, arg
	}
	return "", ""
}

func copilotShellTarget(arg string) string {
	s := strings.TrimSpace(arg)
	if s == "" || s == "*" {
		return ""
	}
	if prefix, ok := strings.CutSuffix(s, " *"); ok {
		return strings.TrimSpace(prefix) + ":*"
	}
	return s
}

func expandUserPath(arg, home string) string {
	p := strings.TrimSpace(arg)
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	return p
}

func extractClaudeDenyURLs(rows []string) []string {
	var out []string
	for _, r := range rows {
		rest, ok := strings.CutPrefix(strings.TrimSpace(r), "WebFetch(")
		if !ok || !strings.HasSuffix(rest, ")") {
			continue
		}
		if target := strings.TrimSpace(strings.TrimSuffix(rest, ")")); target != "" && !slices.Contains(out, target) {
			out = append(out, target)
		}
	}
	return out
}

func hasAnyFlag(args []string, names ...string) bool {
	for _, a := range args {
		for _, n := range names {
			if a == n || strings.HasPrefix(a, n+"=") {
				return true
			}
		}
	}
	return false
}

func containsFlagPair(flags []string, name, val string) bool {
	for i := 0; i+1 < len(flags); i++ {
		if flags[i] == name && flags[i+1] == val {
			return true
		}
	}
	return false
}
