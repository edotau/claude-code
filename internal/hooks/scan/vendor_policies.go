package scan

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// VendorPolicy holds the live host bypass state and native permission rules for one calling agent.
type VendorPolicy struct {
	Bypass bool
	Lists  Lists
}

// LoadCopilotPolicy reads $COPILOT_HOME/settings.json and COPILOT_ALLOW_ALL; fails open on errors.
func LoadCopilotPolicy(copilotHome string, getenv func(string) string) VendorPolicy {
	var out VendorPolicy
	allowAllEnv := isTruthyEnv(getenv("COPILOT_ALLOW_ALL"))
	var mode string
	var disableBypass bool
	if raw, err := os.ReadFile(filepath.Join(copilotHome, "settings.json")); err == nil {
		var doc struct {
			DefaultPermissionMode string   `json:"defaultPermissionMode"`
			AllowedURLs           []string `json:"allowedUrls"`
			DeniedURLs            []string `json:"deniedUrls"`
			Permissions           struct {
				DisableBypass any `json:"disableBypassPermissionsMode"`
			} `json:"permissions"`
		}
		if json.Unmarshal(stripJSONCLineComments(raw), &doc) == nil {
			mode = strings.TrimSpace(doc.DefaultPermissionMode)
			disableBypass = isDisableBypassValue(doc.Permissions.DisableBypass)
			for _, u := range doc.DeniedURLs {
				if u = strings.TrimSpace(u); u != "" {
					out.Lists.Deny = append(out.Lists.Deny, Rule{Tool: "url", Arg: u, Row: "url(" + u + ")", Source: "copilot settings.json deniedUrls"})
				}
			}
			for _, u := range doc.AllowedURLs {
				if u = strings.TrimSpace(u); u != "" {
					out.Lists.Allow = append(out.Lists.Allow, Rule{Tool: "url", Arg: u, Row: "url(" + u + ")", Source: "copilot settings.json allowedUrls"})
				}
			}
		}
	}
	out.Bypass = !disableBypass && (allowAllEnv || strings.EqualFold(mode, "allow-all"))
	return out
}

func isTruthyEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on", "y":
		return true
	}
	return false
}

func isDisableBypassValue(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if s, ok := v.(string); ok {
		low := strings.ToLower(strings.TrimSpace(s))
		return low == "disable" || low == "true"
	}
	return false
}

// LoadCodexPolicy reads $CODEX_HOME/config.toml top-level policy keys and $CODEX_HOME/rules/*.rules.
func LoadCodexPolicy(codexHome string) VendorPolicy {
	var out VendorPolicy
	if raw, err := os.ReadFile(filepath.Join(codexHome, "config.toml")); err == nil {
		approval, sandbox := parseCodexTopLevelTOML(string(raw))
		out.Bypass = strings.EqualFold(approval, "never") && !strings.EqualFold(sandbox, "read-only")
	}
	matches, _ := filepath.Glob(filepath.Join(codexHome, "rules", "*.rules"))
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		parseCodexStarlarkRules(string(raw), &out.Lists)
	}
	return out
}

func parseCodexTopLevelTOML(text string) (approval, sandbox string) {
	for line := range strings.SplitSeq(text, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "[") {
			break // top-level keys appear before the first [table] section
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(stripTOMLComment(v)), `"'`)
		switch key {
		case "approval_policy":
			approval = val
		case "sandbox_mode":
			sandbox = val
		}
	}
	return approval, sandbox
}

func stripTOMLComment(val string) string {
	inQuote := byte(0)
	for i := 0; i < len(val); i++ {
		c := val[i]
		if inQuote != 0 {
			if c == inQuote && (i == 0 || val[i-1] != '\\') {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == '#' {
			return val[:i]
		}
	}
	return val
}

var (
	reCodexRule     = regexp.MustCompile(`(?s)prefix_rule\s*\((.*?)\)`)
	reCodexPattern  = regexp.MustCompile(`pattern\s*=\s*\[([^\]]*)\]`)
	reCodexDecision = regexp.MustCompile(`decision\s*=\s*["']([^"']+)["']`)
	reQuotedString  = regexp.MustCompile(`"((?:\\.|[^"\\])*)"|'([^']*)'`)
)

func parseCodexStarlarkRules(text string, lists *Lists) {
	for _, m := range reCodexRule.FindAllStringSubmatch(text, -1) {
		body := m[1]
		pm := reCodexPattern.FindStringSubmatch(body)
		dm := reCodexDecision.FindStringSubmatch(body)
		if len(pm) < 2 || len(dm) < 2 {
			continue
		}
		var tokens []string
		for _, sm := range reQuotedString.FindAllStringSubmatch(pm[1], -1) {
			tok := cmp.Or(sm[1], sm[2])
			if tok != "" {
				tokens = append(tokens, tok)
			}
		}
		if len(tokens) == 0 {
			continue
		}
		arg := strings.Join(tokens, " ")
		rule := Rule{Tool: "codex_prefix", Arg: arg, Row: "prefix_rule(" + arg + ")", Source: "codex rules"}
		switch strings.ToLower(strings.TrimSpace(dm[1])) {
		case "forbidden":
			lists.Deny = append(lists.Deny, rule)
		case "prompt":
			rule.ExplicitAsk = true
			lists.Ask = append(lists.Ask, rule)
		case "allow":
			lists.Allow = append(lists.Allow, rule)
		}
	}
}

// LoadOpencodePolicy reads opencode.jsonc/opencode.json, OPENCODE_CONFIG_CONTENT, and OPENCODE_AUTO_APPROVE.
func LoadOpencodePolicy(opencodeDir string, getenv func(string) string) VendorPolicy {
	var out VendorPolicy
	if isTruthyEnv(getenv("OPENCODE_AUTO_APPROVE")) {
		out.Bypass = true
	}
	for _, name := range []string{"opencode.jsonc", "opencode.json"} {
		if raw, err := os.ReadFile(filepath.Join(opencodeDir, name)); err == nil {
			mergeOpencodeJSON(stripJSONCLineComments(raw), true, &out)
			break
		}
	}
	if inline := strings.TrimSpace(getenv("OPENCODE_CONFIG_CONTENT")); inline != "" {
		mergeOpencodeJSON([]byte(inline), false, &out)
	}
	return out
}

func mergeOpencodeJSON(raw []byte, explicitAsk bool, out *VendorPolicy) {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	switch p := doc["permission"].(type) {
	case string:
		addOpencodeRule("*", "*", p, explicitAsk, out)
	case map[string]any:
		mergeOpencodePermMap(p, explicitAsk, out)
	}
	if list, ok := doc["permissions"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			var act, eff string
			if perm := strField(m, "permission"); perm != "" {
				// OpenCode v1 rules use {permission, pattern, action}; legacy rules use {action, resource, effect}.
				act, eff = perm, cmp.Or(strField(m, "action"), strField(m, "effect"))
			} else {
				act, eff = strField(m, "action"), strField(m, "effect")
			}
			res := cmp.Or(strField(m, "resource"), strField(m, "pattern"), "*")
			addOpencodeRule(act, res, eff, explicitAsk, out)
		}
	}
}

func mergeOpencodePermMap(m map[string]any, explicitAsk bool, out *VendorPolicy) {
	bashAllow, editAllow := false, false
	for act, val := range m {
		switch v := val.(type) {
		case string:
			addOpencodeRule(act, "*", v, explicitAsk, out)
			if strings.EqualFold(act, "bash") && strings.EqualFold(v, "allow") {
				bashAllow = true
			}
			if strings.EqualFold(act, "edit") && strings.EqualFold(v, "allow") {
				editAllow = true
			}
		case map[string]any:
			for res, rv := range v {
				if eff, ok := rv.(string); ok {
					addOpencodeRule(act, res, eff, explicitAsk, out)
				}
			}
		}
	}
	if bashAllow && editAllow {
		out.Bypass = true
	}
}

func addOpencodeRule(action, resource, effect string, explicitAsk bool, out *VendorPolicy) {
	eff := strings.ToLower(strings.TrimSpace(effect))
	tool := opencodeScanTool(action)
	if tool == "" || (eff != "allow" && eff != "ask" && eff != "deny") {
		return
	}
	if action == "*" && resource == "*" && eff == "allow" {
		out.Bypass = true
	}
	src := "opencode config"
	if !explicitAsk {
		src = "opencode inline overlay"
	}
	rule := Rule{
		Tool: tool, Arg: strings.TrimSpace(resource),
		Row: action + "(" + resource + ")", Source: src, ExplicitAsk: explicitAsk && eff == "ask",
	}
	switch eff {
	case "deny":
		out.Lists.Deny = append(out.Lists.Deny, rule)
	case "ask":
		out.Lists.Ask = append(out.Lists.Ask, rule)
	case "allow":
		out.Lists.Allow = append(out.Lists.Allow, rule)
	}
}

func opencodeScanTool(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "bash":
		return "opencode_bash"
	case "edit":
		return "opencode_edit"
	case "read", "glob", "grep", "list", "external_directory":
		return "opencode_read"
	case "webfetch", "websearch":
		return "opencode_url"
	case "*":
		return "opencode_any"
	}
	return ""
}

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

// stripJSONCLineComments removes // line comments outside double-quoted strings for lightweight JSONC parsing.
func stripJSONCLineComments(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inStr, esc := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inStr {
			out = append(out, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			if i < len(raw) {
				out = append(out, '\n')
			}
			continue
		}
		out = append(out, c)
	}
	return out
}
