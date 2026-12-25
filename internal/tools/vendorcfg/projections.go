package vendorcfg

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/platform/textx"
)

// MirrorPrefix opens the header of a rule mirrored from another vendor's file: "<!-- mirror from=<source> -->".
const MirrorPrefix = "<!-- mirror from="

const antigravityRuleLimit = 24 * 1024

var reBraceGlob = regexp.MustCompile(`\{([^{}]+)\}`)

// verifiedAgyTools is the verified Antigravity custom subagent tool set; unknown names can hang subagents.
var verifiedAgyTools = map[string]bool{
	"read_file":   true,
	"edit_file":   true,
	"write_file":  true,
	"run_command": true,
	"manage_task": true,
	"search_web":  true,
}

// vendorPreamble opens every projected instruction file: it is the one text other agents get and Claude does not.
const vendorPreamble = "Paths below are relative to `~/.claude`. Where the text names a Claude Code tool (`Agent`, `Read`, `Edit`,\n" +
	"`mcp__harness-mods__<tool>`), use your own equivalent, or `<tool>` on the `harness` MCP server.\n\n"

// ProjectInstruction renders a vendor global instruction file from CLAUDE.md, with coreRules inlined after it.
func ProjectInstruction(claudeMD []byte, coreRules ...[]byte) []byte {
	var b strings.Builder
	b.WriteString(vendorPreamble)
	b.WriteString(strings.TrimRight(stripLeadingProvenance(string(claudeMD)), "\r\n") + "\n")
	for _, raw := range coreRules {
		_, body, _ := textx.SplitFrontmatter(string(raw))
		b.WriteString("\n" + strings.Trim(body, "\r\n") + "\n")
	}
	return []byte(b.String())
}

// ProjectAntigravityRule renders an Antigravity rule, core ones always on; ok=false past the 24 KB file limit.
func ProjectAntigravityRule(name string, raw []byte, paths []string, core bool) ([]byte, bool, error) {
	_, body, _ := textx.SplitFrontmatter(string(raw))
	body = strings.TrimLeft(body, "\r\n")
	if strings.TrimSpace(body) == "" {
		return nil, false, nil
	}
	fm := map[string]any{}
	switch {
	case core:
		fm["trigger"] = "always_on"
	case len(paths) > 0:
		fm["trigger"] = "glob"
		fm["globs"] = strings.Join(FormatAntigravityGlobs(paths), ", ")
	default:
		fm["trigger"] = "model_decision"
		fm["description"] = ruleDescription(name, body)
	}
	doc, err := FormatFrontmatter(fm, body)
	if err != nil {
		return nil, false, err
	}
	if len(doc) > antigravityRuleLimit {
		return nil, false, nil
	}
	return doc, true, nil
}

// ProjectCopilotInstruction renders $COPILOT_HOME/instructions/<name>.instructions.md; ok=false when unscoped.
func ProjectCopilotInstruction(name string, raw []byte, paths []string, core bool) ([]byte, bool) {
	_, body, _ := textx.SplitFrontmatter(string(raw))
	body = strings.TrimLeft(body, "\r\n")
	if strings.TrimSpace(body) == "" {
		return nil, false
	}
	applyTo := "**"
	if !core {
		var globs []string
		for _, g := range paths {
			for _, exp := range ExpandGlobBraces(strings.TrimSpace(g)) {
				if exp != "" && !slices.Contains(globs, exp) {
					globs = append(globs, exp)
				}
			}
		}
		if len(globs) == 0 {
			return nil, false
		}
		applyTo = strings.Join(globs, ",")
	}
	doc, err := FormatFrontmatter(map[string]any{"applyTo": applyTo}, body)
	return doc, err == nil
}

// ProjectSubagent renders a roster agent for another host; `claude` becomes a relay there, as it runs elsewhere.
func ProjectSubagent(target, name string, raw []byte) (string, []byte, error) {
	fmText, body, hasFM := textx.SplitFrontmatter(string(raw))
	meta := map[string]any{}
	if hasFM {
		_ = yaml.Unmarshal([]byte(fmText), &meta)
	}
	agentName := strings.TrimSpace(str(meta, "name"))
	if agentName == "" {
		agentName = name
	}
	desc := strings.TrimSpace(str(meta, "description"))
	if desc == "" {
		desc = FirstParagraph(body)
	}
	cleanBody := strings.TrimLeft(body, "\r\n")
	if strings.EqualFold(agentName, claudeRelay.Name) {
		desc, cleanBody = strings.Join(claudeRelay.Description, " "), claudeRelay.Body()
		meta = map[string]any{"tools": []any{"Bash"}, "maxTurns": 100, "color": claudeRelay.Color}
	}
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "antigravity", "gemini":
		return renderAgySubagent(agentName, desc, cleanBody, meta)
	case "codex":
		return renderCodexSubagent(agentName, desc, cleanBody)
	case "copilot":
		return renderCopilotSubagent(agentName, desc, cleanBody, meta)
	case "opencode":
		return renderOpencodeSubagent(agentName, desc, cleanBody, meta)
	default:
		return "", nil, fmt.Errorf("vendorcfg: unsupported subagent target %q", target)
	}
}

func renderAgySubagent(name, desc, body string, meta map[string]any) (string, []byte, error) {
	fm := map[string]any{
		"name":        strings.ToLower(name),
		"description": desc,
		"subagent":    true,
		"mainAgent":   false,
		"tools":       selectAgySubagentTools(name, meta),
	}
	out, err := FormatFrontmatter(fm, body)
	return strings.ToLower(name) + ".md", out, err
}

func renderCodexSubagent(name, desc, body string) (string, []byte, error) {
	var buf bytes.Buffer
	doc := map[string]any{
		"name":                   strings.ToLower(name),
		"description":            desc,
		"developer_instructions": strings.TrimRight(body, "\r\n") + "\n",
	}
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return "", nil, err
	}
	return strings.ToLower(name) + ".toml", buf.Bytes(), nil
}

func renderCopilotSubagent(name, desc, body string, meta map[string]any) (string, []byte, error) {
	fm := map[string]any{
		"name":        strings.ToLower(name),
		"description": desc,
	}
	if tools := copilotSubagentTools(meta); len(tools) > 0 {
		fm["tools"] = tools
	}
	out, err := FormatFrontmatter(fm, body)
	return strings.ToLower(name) + ".md", out, err
}

// copilotToolAliases are Copilot's custom-agent tool aliases; a list without "agent" cannot hand off tasks.
var copilotToolAliases = []string{"execute", "read", "edit", "search", "agent", "web", "todo"}

// copilotSubagentTools maps Claude tool names onto Copilot aliases; nil allows every tool.
func copilotSubagentTools(meta map[string]any) []string {
	if tools := stringList(meta["tools"]); len(tools) > 0 {
		var out []string
		for _, t := range tools {
			mapped := copilotToolAlias(t)
			if mapped == "" {
				mapped = strings.TrimSpace(t)
			}
			if mapped != "" && !slices.Contains(out, mapped) {
				out = append(out, mapped)
			}
		}
		return out
	}
	var denied []string
	for _, t := range stringList(meta["disallowedTools"]) {
		if alias := copilotToolAlias(t); alias != "" {
			denied = append(denied, alias)
		}
	}
	if len(denied) == 0 {
		return nil
	}
	var out []string
	for _, alias := range copilotToolAliases {
		if !slices.Contains(denied, alias) {
			out = append(out, alias)
		}
	}
	return append(out, "harness")
}

func copilotToolAlias(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "shell", "execute":
		return "execute"
	case "read", "notebookread":
		return "read"
	case "edit", "multiedit", "write", "notebookedit":
		return "edit"
	case "grep", "glob":
		return "search"
	case "agent", "task":
		return "agent"
	case "websearch", "webfetch":
		return "web"
	case "todowrite":
		return "todo"
	}
	return ""
}

func renderOpencodeSubagent(name, desc, body string, meta map[string]any) (string, []byte, error) {
	id := strings.ToLower(name)
	fm := map[string]any{
		"name":        id,
		"description": desc,
		"mode":        "subagent",
	}
	if steps, ok := meta["maxTurns"].(int); ok && steps > 0 {
		fm["steps"] = steps
	}
	if perms := opencodeSubagentPermissions(stringList(meta["tools"]), stringList(meta["disallowedTools"])); len(perms) > 0 {
		fm["permissions"] = perms
	}
	if hex := claudeColorHex[strings.ToLower(str(meta, "color"))]; hex != "" {
		fm["color"] = hex
	}
	out, err := FormatFrontmatter(fm, body)
	return id + ".md", out, err
}

// claudeColorHex gives Claude's named agent colors as the hex strings OpenCode's `color` takes.
var claudeColorHex = map[string]string{
	"red": "#ef4444", "blue": "#3b82f6", "green": "#22c55e", "yellow": "#eab308",
	"purple": "#a855f7", "orange": "#f97316", "pink": "#ec4899", "cyan": "#06b6d4",
}

// opencodeSubagentPermissions converts exclusive tools or disallowedTools lists into ordered OpenCode v2 rules.
func opencodeSubagentPermissions(tools, disallowed []string) []map[string]string {
	if len(tools) > 0 {
		rules := []map[string]string{{"action": "*", "resource": "*", "effect": "deny"}}
		return appendOpencodeRules(rules, tools, "allow")
	}
	if len(disallowed) == 0 {
		return nil
	}
	rules := appendOpencodeRules(nil, disallowed, "deny")
	if len(rules) == 0 {
		return nil
	}
	return append([]map[string]string{{"action": "*", "resource": "*", "effect": "allow"}}, rules...)
}

func appendOpencodeRules(rules []map[string]string, names []string, effect string) []map[string]string {
	for _, t := range names {
		var action string
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "bash":
			action = "shell"
		case "read", "glob", "grep":
			action = "read"
		case "edit", "write", "multiedit", "notebookedit":
			action = "edit"
		case "webfetch", "websearch":
			action = "webfetch"
		case "agent", "task":
			action = "task"
		default:
			continue
		}
		if !slices.ContainsFunc(rules, func(r map[string]string) bool { return r["action"] == action }) {
			rules = append(rules, map[string]string{"action": action, "resource": "*", "effect": effect})
		}
	}
	return rules
}

// selectAgySubagentTools maps Claude agent metadata strictly onto Antigravity's verified tool names.
func selectAgySubagentTools(name string, meta map[string]any) []string {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "plan", "explore":
		return []string{"read_file", "run_command", "manage_task", "search_web"}
	case "codex", "copilot", "opencode", "gemini":
		return []string{"read_file", "run_command", "manage_task"}
	}
	if isReadOnlyAgentMeta(meta) {
		return []string{"read_file", "run_command", "manage_task", "search_web"}
	}
	rawTools := stringList(meta["tools"])
	if len(rawTools) == 0 {
		return []string{"read_file", "edit_file", "write_file", "run_command", "manage_task", "search_web"}
	}
	var out []string
	for _, t := range rawTools {
		for _, mapped := range mapClaudeToolToAgy(t) {
			if verifiedAgyTools[mapped] && !slices.Contains(out, mapped) {
				out = append(out, mapped)
			}
		}
	}
	if len(out) == 0 {
		return []string{"read_file", "run_command"}
	}
	return out
}

func isReadOnlyAgentMeta(meta map[string]any) bool {
	if ro, ok := meta["readOnly"].(bool); ok && ro {
		return true
	}
	var noWrite, noEdit bool
	for _, t := range stringList(meta["disallowedTools"]) {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "write":
			noWrite = true
		case "edit":
			noEdit = true
		}
	}
	return noWrite && noEdit
}

func mapClaudeToolToAgy(tool string) []string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "read", "read_file", "glob", "grep":
		return []string{"read_file"}
	case "edit", "edit_file":
		return []string{"edit_file"}
	case "write", "write_file":
		return []string{"write_file"}
	case "bash", "run_command":
		return []string{"run_command", "manage_task"}
	case "manage_task":
		return []string{"manage_task"}
	case "websearch", "webfetch", "search_web":
		return []string{"search_web"}
	default:
		return nil
	}
}

// FormatFrontmatter renders a YAML frontmatter block followed by body.
func FormatFrontmatter(fm map[string]any, body string) ([]byte, error) {
	rawFM, err := yaml.Marshal(fm)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.Write(rawFM)
	buf.WriteString("---\n\n")
	buf.WriteString(strings.TrimRight(body, "\r\n"))
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func stripLeadingProvenance(s string) string {
	trimmed := strings.TrimLeft(s, "\r\n")
	if strings.HasPrefix(trimmed, MirrorPrefix) {
		if _, after, ok := strings.Cut(trimmed, "-->"); ok {
			return strings.TrimLeft(after, "\r\n")
		}
	}
	return trimmed
}

// FormatAntigravityGlobs expands brace globs and ensures Antigravity's leading "**/" prefix.
func FormatAntigravityGlobs(globs []string) []string {
	var out []string
	for _, g := range globs {
		for _, exp := range ExpandGlobBraces(strings.TrimSpace(g)) {
			if exp == "" {
				continue
			}
			if !strings.HasPrefix(exp, "**/") && !strings.HasPrefix(exp, "/") {
				exp = "**/" + exp
			}
			if !slices.Contains(out, exp) {
				out = append(out, exp)
			}
		}
	}
	return out
}

// ExpandGlobBraces expands simple brace alternations (e.g. "**/*.{ts,tsx}" -> "**/*.ts", "**/*.tsx").
func ExpandGlobBraces(pattern string) []string {
	loc := reBraceGlob.FindStringSubmatchIndex(pattern)
	if loc == nil {
		return []string{pattern}
	}
	prefix, suffix := pattern[:loc[0]], pattern[loc[1]:]
	var out []string
	for alt := range strings.SplitSeq(pattern[loc[2]:loc[3]], ",") {
		out = append(out, ExpandGlobBraces(prefix+strings.TrimSpace(alt)+suffix)...)
	}
	return out
}

func ruleDescription(name, body string) string {
	if p := FirstParagraph(body); p != "" {
		if len(p) > 160 {
			p = strings.TrimSpace(p[:157]) + "..."
		}
		return p
	}
	return "Harness rule guidance (" + name + ")"
}

// FirstParagraph returns the first non-heading, non-comment prose line in body.
func FirstParagraph(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "<!--") || strings.HasPrefix(s, "---") {
			continue
		}
		return s
	}
	return ""
}
