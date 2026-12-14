package migrate

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

const (
	antigravityRuleLimit = 24 * 1024
	provenancePrefix     = "<!-- migrated-by: claude-code"
)

var reArgPositional = regexp.MustCompile(`\$[1-9]\b`)

// IsMigratedMirror reports whether raw opens with the header RenderRule writes; a mirror is never read as a source.
func IsMigratedMirror(raw []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), provenancePrefix)
}

// ParseSkillMarkdown parses a SKILL.md document into a neutral Skill.
func ParseSkillMarkdown(src Vendor, name, dir string, raw []byte) Skill {
	fmText, body, hasFM := textx.SplitFrontmatter(string(raw))
	s := Skill{Source: src, Name: name, Dir: dir, Body: strings.TrimLeft(body, "\r\n")}
	if hasFM {
		var m map[string]any
		if yaml.Unmarshal([]byte(fmText), &m) == nil {
			if n, _ := m["name"].(string); n != "" {
				s.Name = n
			}
			s.Description, _ = m["description"].(string)
			s.NoModel, _ = m["disable-model-invocation"].(bool)
			s.AllowedTool = anyStringSlice(m["allowed-tools"])
			delete(m, "name")
			delete(m, "description")
			delete(m, "disable-model-invocation")
			delete(m, "allowed-tools")
			if len(m) > 0 {
				s.Extra = m
			}
		}
	}
	return s
}

// RenderSkillMarkdown serializes a Skill for target, synthesizing required frontmatter when needed.
func RenderSkillMarkdown(target Vendor, s Skill) ([]byte, []loss.Loss) {
	var items []loss.Loss
	desc := strings.TrimSpace(s.Description)
	if desc == "" && target == VendorAntigravity {
		desc = firstParagraph(s.Body)
		if desc == "" {
			desc = "Migrated skill " + s.Name
		}
		items = append(items, loss.Loss{
			Vendor: string(target),
			Path:   "skills." + s.Name + ".description",
			Kind:   loss.Degraded,
			Detail: "synthesized description from opening paragraph",
		})
	}
	fm := map[string]any{"name": s.Name}
	if desc != "" {
		fm["description"] = desc
	}
	if target == VendorClaude {
		if len(s.AllowedTool) > 0 {
			fm["allowed-tools"] = s.AllowedTool
		}
		if s.NoModel {
			fm["disable-model-invocation"] = true
		}
	} else if len(s.AllowedTool) > 0 || s.NoModel {
		items = append(items, loss.Loss{
			Vendor: string(target),
			Path:   "skills." + s.Name,
			Kind:   loss.Dropped,
			Detail: "claude-specific skill frontmatter (allowed-tools / disable-model-invocation) dropped",
		})
	}
	return formatFrontmatterDoc(fm, s.Body), items
}

// NormalizeCommandPlaceholders rewrites vendor argument placeholders ($ARGUMENTS, $1, ${input:args}) to {{args}}.
func NormalizeCommandPlaceholders(body string) string {
	out := strings.ReplaceAll(body, "$ARGUMENTS", "{{args}}")
	out = strings.ReplaceAll(out, "${input:args}", "{{args}}")
	out = reArgPositional.ReplaceAllString(out, "{{args}}")
	return out
}

// FormatCommandPlaceholders rewrites neutral {{args}} into target's native command placeholder syntax.
func FormatCommandPlaceholders(target Vendor, body string) string {
	switch target {
	case VendorClaude, VendorCodex, VendorOpencode:
		return strings.ReplaceAll(body, "{{args}}", "$ARGUMENTS")
	case VendorCopilot, VendorVSCode:
		return strings.ReplaceAll(body, "{{args}}", "${input:args}")
	case VendorGemini:
		return body
	default:
		return strings.ReplaceAll(body, "{{args}}", "what the user asked for")
	}
}

// CommandToSkill converts a slash command into a Skill for targets without a separate command store.
func CommandToSkill(cmd Command) Skill {
	desc := strings.TrimSpace(cmd.Description)
	if desc == "" {
		desc = firstParagraph(cmd.Body)
	}
	body := FormatCommandPlaceholders(VendorAntigravity, cmd.Body)
	return Skill{
		Source:      cmd.Source,
		Name:        cmd.Name,
		Description: desc,
		Body:        body,
	}
}

// ParseCommand reads a vendor command/prompt file into a neutral Command.
func ParseCommand(src Vendor, name string, raw []byte) (Command, error) {
	if src == VendorGemini {
		var doc struct {
			Description string `toml:"description"`
			Prompt      string `toml:"prompt"`
		}
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return Command{}, fmt.Errorf("parse gemini command %s: %w", name, err)
		}
		return Command{
			Source:      src,
			Name:        name,
			Description: doc.Description,
			Body:        NormalizeCommandPlaceholders(doc.Prompt),
		}, nil
	}
	fmText, body, hasFM := textx.SplitFrontmatter(string(raw))
	cmd := Command{Source: src, Name: name, Body: NormalizeCommandPlaceholders(strings.TrimLeft(body, "\r\n"))}
	if hasFM {
		var m map[string]any
		if yaml.Unmarshal([]byte(fmText), &m) == nil {
			cmd.Description, _ = m["description"].(string)
			cmd.ArgHint, _ = m["argument-hint"].(string)
		}
	}
	return cmd, nil
}

// RenderCommand formats a neutral Command for target.
func RenderCommand(target Vendor, cmd Command) ([]byte, []loss.Loss, error) {
	body := FormatCommandPlaceholders(target, cmd.Body)
	if target == VendorGemini {
		var buf bytes.Buffer
		doc := map[string]any{"description": cmd.Description, "prompt": body}
		if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
			return nil, nil, err
		}
		return buf.Bytes(), nil, nil
	}
	fm := map[string]any{}
	if cmd.Description != "" {
		fm["description"] = cmd.Description
	}
	if cmd.ArgHint != "" && (target == VendorClaude || target == VendorCodex) {
		fm["argument-hint"] = cmd.ArgHint
	}
	if len(fm) == 0 {
		return []byte(body), nil, nil
	}
	return formatFrontmatterDoc(fm, body), nil, nil
}

// ParseSubagent reads a vendor subagent definition into a neutral Subagent.
func ParseSubagent(src Vendor, name string, raw []byte) (Subagent, []loss.Loss, error) {
	if src == VendorCodex {
		var doc struct {
			Name                  string `toml:"name"`
			Description           string `toml:"description"`
			DeveloperInstructions string `toml:"developer_instructions"`
		}
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return Subagent{}, nil, fmt.Errorf("parse codex agent %s: %w", name, err)
		}
		n := doc.Name
		if n == "" {
			n = name
		}
		return Subagent{Source: src, Name: n, Description: doc.Description, Prompt: doc.DeveloperInstructions}, nil, nil
	}
	fmText, body, hasFM := textx.SplitFrontmatter(string(raw))
	a := Subagent{Source: src, Name: name, Prompt: strings.TrimLeft(body, "\r\n")}
	var items []loss.Loss
	if hasFM {
		var m map[string]any
		if yaml.Unmarshal([]byte(fmText), &m) == nil {
			if n, _ := m["name"].(string); n != "" {
				a.Name = n
			}
			a.Description, _ = m["description"].(string)
			a.Model, _ = m["model"].(string)
			if rawTools := extractAgentTools(m["tools"]); len(rawTools) > 0 {
				a.ToolsSet = true
				a.Tools, items = DecodeTools(src, rawTools)
			}
		}
	}
	return a, items, nil
}

// RenderSubagent formats a neutral Subagent for target.
func RenderSubagent(target Vendor, a Subagent) ([]byte, []loss.Loss, error) {
	var items []loss.Loss
	if a.Model != "" && target != a.Source {
		items = append(items, loss.Loss{
			Vendor: string(target),
			Path:   "agents." + a.Name + ".model",
			Kind:   loss.Dropped,
			Detail: "model identifiers are vendor-specific and not carried across agents",
		})
	}
	desc := strings.TrimSpace(a.Description)
	if desc == "" {
		desc = firstParagraph(a.Prompt)
	}
	if target == VendorCodex {
		_, toolLoss := EncodeTools(target, a.Tools, a.ToolsSet)
		items = append(items, toolLoss...)
		var buf bytes.Buffer
		doc := map[string]any{
			"name":                   a.Name,
			"description":            desc,
			"developer_instructions": a.Prompt,
		}
		if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
			return nil, items, err
		}
		return buf.Bytes(), items, nil
	}
	tools, toolLoss := EncodeTools(target, a.Tools, a.ToolsSet)
	items = append(items, toolLoss...)
	fm := buildAgentFrontmatter(target, a, desc, tools)
	return formatFrontmatterDoc(fm, a.Prompt), items, nil
}

func buildAgentFrontmatter(target Vendor, a Subagent, desc string, tools []string) map[string]any {
	fm := map[string]any{"description": desc}
	switch target {
	case VendorAntigravity:
		fm["name"] = SafeAntigravityAgentName(a.Source, a.Name)
		fm["subagent"] = true
		fm["mainAgent"] = false
		fm["tools"] = tools
	case VendorOpencode:
		fm["mode"] = "subagent"
		if len(tools) > 0 {
			tm := make(map[string]bool, len(tools))
			for _, t := range tools {
				tm[t] = true
			}
			fm["tools"] = tm
		}
	default:
		fm["name"] = a.Name
		if len(tools) > 0 {
			fm["tools"] = tools
		}
	}
	return fm
}

// ParseRule reads a vendor instruction or scoped rule file into a neutral Rule.
func ParseRule(src Vendor, scope Scope, name string, raw []byte) Rule {
	fmText, body, hasFM := textx.SplitFrontmatter(string(raw))
	r := Rule{Source: src, Scope: scope, Name: name, Trigger: TriggerAlwaysOn, Body: strings.TrimLeft(body, "\r\n")}
	if !hasFM {
		return r
	}
	var m map[string]any
	if yaml.Unmarshal([]byte(fmText), &m) != nil {
		return r
	}
	r.Description, _ = m["description"].(string)
	globs := parseRuleGlobs(m)
	r.Globs = globs
	switch src {
	case VendorCursor:
		always, _ := m["alwaysApply"].(bool)
		switch {
		case always:
			r.Trigger = TriggerAlwaysOn
		case len(globs) > 0:
			r.Trigger = TriggerGlob
		case r.Description != "":
			r.Trigger = TriggerModelDecision
		default:
			r.Trigger = TriggerManual
		}
	case VendorAntigravity:
		if trig, _ := m["trigger"].(string); trig != "" {
			r.Trigger = RuleTrigger(trig)
		}
	default:
		if len(globs) > 0 {
			r.Trigger = TriggerGlob
		}
	}
	return r
}

// RenderRule formats a neutral Rule for target; returns nil bytes when the rule violates a hard target limit.
func RenderRule(target Vendor, r Rule) ([]byte, []loss.Loss) {
	var items []loss.Loss
	var out []byte
	switch target {
	case VendorAntigravity:
		fm := map[string]any{"trigger": string(r.Trigger)}
		if r.Trigger == TriggerGlob && len(r.Globs) > 0 {
			fm["globs"] = strings.Join(vendorcfg.FormatAntigravityGlobs(r.Globs), ", ")
		}
		if r.Description != "" && r.Trigger == TriggerModelDecision {
			fm["description"] = r.Description
		}
		out = formatFrontmatterDoc(fm, r.Body)
		if len(out) > antigravityRuleLimit {
			items = append(items, loss.Loss{
				Vendor: string(target),
				Path:   "rules." + r.Name,
				Kind:   loss.Unsupported,
				Detail: fmt.Sprintf("rule is %d bytes, exceeding Antigravity's 24 KB cap; not truncated", len(out)),
			})
			return nil, items
		}
	case VendorCursor:
		fm := map[string]any{"alwaysApply": r.Trigger == TriggerAlwaysOn}
		if len(r.Globs) > 0 {
			fm["globs"] = strings.Join(r.Globs, ", ")
		}
		if r.Description != "" {
			fm["description"] = r.Description
		}
		out = formatFrontmatterDoc(fm, r.Body)
	case VendorCopilot, VendorVSCode:
		if len(r.Globs) > 0 {
			out = formatFrontmatterDoc(map[string]any{"applyTo": strings.Join(r.Globs, ",")}, r.Body)
		} else {
			out = []byte(r.Body)
		}
	case VendorClaude:
		if len(r.Globs) > 0 {
			out = formatFrontmatterDoc(map[string]any{"paths": r.Globs}, r.Body)
		} else {
			out = []byte(r.Body)
		}
	default:
		header := fmt.Sprintf("%s from=%s -->\n\n", provenancePrefix, r.Source)
		out = []byte(header + r.Body)
	}
	return out, items
}

// ExpandGlobBraces expands simple brace alternations (e.g. "**/*.{ts,tsx}" -> "**/*.ts", "**/*.tsx").
func ExpandGlobBraces(pattern string) []string {
	return vendorcfg.ExpandGlobBraces(pattern)
}

func parseRuleGlobs(m map[string]any) []string {
	for _, key := range []string{"globs", "paths", "applyTo"} {
		if v, ok := m[key]; ok {
			if list := anyStringSlice(v); len(list) > 0 {
				return list
			}
		}
	}
	return nil
}

func extractAgentTools(v any) []string {
	if list := anyStringSlice(v); len(list) > 0 {
		return list
	}
	if m, ok := v.(map[string]any); ok {
		var out []string
		for k, val := range m {
			if b, ok := val.(bool); ok && b {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	return nil
}

func anyStringSlice(v any) []string {
	switch x := v.(type) {
	case string:
		return splitCommaOutsideBraces(x)
	case []any:
		var out []string
		for _, it := range x {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []string:
		return slices.Clone(x)
	}
	return nil
}

func splitCommaOutsideBraces(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

func formatFrontmatterDoc(fm map[string]any, body string) []byte {
	out, _ := vendorcfg.FormatFrontmatter(fm, strings.TrimLeft(body, "\r\n"))
	return out
}

func firstParagraph(body string) string {
	s := vendorcfg.FirstParagraph(body)
	if len(s) > 160 {
		return s[:157] + "..."
	}
	return s
}
