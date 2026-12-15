package vendorcfg

import (
	"cmp"
	"encoding/json"
	"strings"
)

// OpencodePermissionRule is one entry in OpenCode v2's ordered permissions ruleset (last-match-wins).
type OpencodePermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// OpencodeAppSettings holds effective permission state decoded from opencode.jsonc and inline env overlays.
type OpencodeAppSettings struct {
	AutoApprove bool
	Rules       []OpencodePermissionRule
}

// ReadOpencodeAppSettings decodes OpenCode v1/v2 permission config from opencode.jsonc, inline JSON, and env.
func ReadOpencodeAppSettings(jsoncRaw []byte, inlineJSON, autoEnv string) (OpencodeAppSettings, bool) {
	var out OpencodeAppSettings
	if low := strings.ToLower(strings.TrimSpace(autoEnv)); low == "1" || low == "true" {
		out.AutoApprove = true
	}
	has := out.AutoApprove
	for _, raw := range [][]byte{StripJSONC(jsoncRaw), []byte(inlineJSON)} {
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		rules, auto := parseOpencodePermissionDoc(doc)
		if auto {
			out.AutoApprove = true
		}
		if len(rules) > 0 {
			out.Rules = append(out.Rules, rules...)
		}
		has = has || auto || len(rules) > 0
	}
	return out, has
}

func parseOpencodePermissionDoc(doc map[string]any) ([]OpencodePermissionRule, bool) {
	var rules []OpencodePermissionRule
	auto := false
	switch p := doc["permission"].(type) {
	case string:
		eff := strings.ToLower(strings.TrimSpace(p))
		if eff == "allow" || eff == "ask" || eff == "deny" {
			rules = append(rules, OpencodePermissionRule{Action: "*", Resource: "*", Effect: eff})
			auto = eff == "allow"
		}
	case map[string]any:
		rules = append(rules, parseOpencodePermissionMap(p)...)
		if strings.EqualFold(str(p, "bash"), "allow") && strings.EqualFold(str(p, "edit"), "allow") {
			auto = true
		}
	}
	if list, ok := doc["permissions"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			action := cmp.Or(str(m, "action"), str(m, "permission"))
			res := cmp.Or(str(m, "resource"), str(m, "pattern"), "*")
			eff := strings.ToLower(strings.TrimSpace(cmp.Or(str(m, "effect"), str(m, "action"))))
			if action == "" || (eff != "allow" && eff != "ask" && eff != "deny") {
				continue
			}
			rules = append(rules, OpencodePermissionRule{Action: action, Resource: res, Effect: eff})
			if action == "*" && res == "*" && eff == "allow" {
				auto = true
			}
		}
	}
	return rules, auto
}

func parseOpencodePermissionMap(m map[string]any) []OpencodePermissionRule {
	var out []OpencodePermissionRule
	for action, val := range m {
		switch v := val.(type) {
		case string:
			eff := strings.ToLower(strings.TrimSpace(v))
			if eff == "allow" || eff == "ask" || eff == "deny" {
				out = append(out, OpencodePermissionRule{Action: action, Resource: "*", Effect: eff})
			}
		case map[string]any:
			for res, rv := range v {
				eff := strings.ToLower(strings.TrimSpace(asString(rv)))
				if eff == "allow" || eff == "ask" || eff == "deny" {
					out = append(out, OpencodePermissionRule{Action: action, Resource: res, Effect: eff})
				}
			}
		}
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// MapClaudeToOpencodePermissions translates Claude settings.json into OpenCode's last-match-wins ruleset.
func MapClaudeToOpencodePermissions(claudeJSON []byte, home string) ([]OpencodePermissionRule, error) {
	src, err := decodeClaudeSettings(claudeJSON)
	if err != nil {
		return nil, err
	}
	perms := obj(src, "permissions")
	var rules []OpencodePermissionRule
	if strings.EqualFold(str(perms, "defaultMode"), "bypassPermissions") {
		rules = append(rules, OpencodePermissionRule{Action: "*", Resource: "*", Effect: "allow"})
	}
	// OpenCode evaluates rules last-match-wins: emit allow first, ask second, deny last.
	rules = append(rules, mapOpencodeBucket(stringList(perms["allow"]), "allow", home)...)
	rules = append(rules, mapOpencodeBucket(stringList(perms["ask"]), "ask", home)...)
	rules = append(rules, mapOpencodeBucket(stringList(perms["deny"]), "deny", home)...)
	return rules, nil
}

func mapOpencodeBucket(rows []string, effect, home string) []OpencodePermissionRule {
	var out []OpencodePermissionRule
	for _, row := range rows {
		if rule, ok := translateOpencodeRule(row, effect, home); ok {
			out = append(out, rule)
		}
	}
	return out
}

func translateOpencodeRule(row, effect, home string) (OpencodePermissionRule, bool) {
	r := strings.TrimSpace(row)
	switch r {
	case "Edit", "Write":
		return OpencodePermissionRule{Action: "edit", Resource: "*", Effect: effect}, true
	case "Read":
		return OpencodePermissionRule{Action: "read", Resource: "*", Effect: effect}, true
	case "WebFetch":
		return OpencodePermissionRule{Action: "webfetch", Resource: "*", Effect: effect}, true
	}
	tool, rest, ok := strings.Cut(r, "(")
	if !ok || !strings.HasSuffix(rest, ")") {
		return OpencodePermissionRule{}, false
	}
	arg := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
	switch tool {
	case "Bash":
		res := strings.TrimSpace(arg)
		if pfx, has := strings.CutSuffix(res, ":*"); has {
			res = strings.TrimSpace(pfx) + " *"
		}
		return OpencodePermissionRule{Action: "shell", Resource: cmp.Or(res, "*"), Effect: effect}, true
	case "Edit", "Write":
		return OpencodePermissionRule{Action: "edit", Resource: cmp.Or(expandUserPath(arg, home), "*"), Effect: effect}, true
	case "Read":
		return OpencodePermissionRule{Action: "read", Resource: cmp.Or(expandUserPath(arg, home), "*"), Effect: effect}, true
	case "WebFetch":
		return OpencodePermissionRule{Action: "webfetch", Resource: cmp.Or(arg, "*"), Effect: effect}, true
	}
	return OpencodePermissionRule{}, false
}

// MergeOpencodeConfigOverlay prepends harness rules ahead of existing permissions in an inline JSON config.
func MergeOpencodeConfigOverlay(existingInlineJSON string, rules []OpencodePermissionRule) (string, error) {
	if len(rules) == 0 {
		return existingInlineJSON, nil
	}
	doc := map[string]any{"$schema": "https://opencode.ai/config.json"}
	if strings.TrimSpace(existingInlineJSON) != "" {
		if err := json.Unmarshal([]byte(existingInlineJSON), &doc); err != nil {
			return "", err
		}
	}
	if strings.EqualFold(str(doc, "permission"), "deny") {
		return existingInlineJSON, nil
	}
	merged := make([]any, 0, len(rules)+4)
	for _, r := range rules {
		merged = append(merged, r)
	}
	if existing, ok := doc["permissions"].([]any); ok {
		merged = append(merged, existing...)
	}
	doc["permissions"] = merged
	raw, err := json.Marshal(doc)
	return string(raw), err
}
