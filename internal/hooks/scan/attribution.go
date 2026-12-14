package scan

import (
	"os"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

// attributionClaim matches a comment crediting code to the harness or an AI agent, from any provider or vendor CLI.
var attributionClaim = regexp.MustCompile(`(?i)\b(written|generated|created|authored|produced|made)\s+` +
	`(by|with|using|via)\s+(an?\s+|the\s+)?` +
	`(claude([\s-]?code)?|anthropic|codex|openai|chat\s?gpt|gpt-?\d|copilot|gemini|antigravity|agy|opencode|` +
	`ai\b|llm|language\s+model|assistant)`)

// attributionCheck denies a write to a Go file that adds such a comment (owner, 2026-12-14; standing requirement 15).
func (s *source) attributionCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.kind != kindWrite {
		return "", ""
	}
	write, ok := in.ToolWrite()
	if !ok {
		return "", ""
	}
	for _, p := range c.paths {
		if !strings.HasSuffix(p, ".go") {
			continue
		}
		if line := addedAttribution(p, write); line != "" {
			return event.VerdictDeny, "a Go comment may not credit the harness or an AI agent: " + line
		}
	}
	return "", ""
}

// addedAttribution is the first new comment line in the write that makes the claim; lines already in the file pass.
func addedAttribution(path string, w event.ToolWrite) string {
	var before, after []string
	if w.Whole {
		raw, _ := os.ReadFile(path) // a new file has no lines before
		before, after = strings.Split(string(raw), "\n"), strings.Split(w.Content, "\n")
	}
	for _, e := range w.Edits {
		before, after = append(before, strings.Split(e.Old, "\n")...), append(after, strings.Split(e.New, "\n")...)
	}
	held := make(map[string]bool, len(before))
	for _, line := range before {
		held[strings.TrimSpace(line)] = true
	}
	for _, line := range after {
		line = strings.TrimSpace(line)
		if held[line] {
			continue
		}
		if comment := goComment(line); comment != "" && attributionClaim.MatchString(comment) {
			return line
		}
	}
	return ""
}

// goComment is the comment text on a line: a // tail, or a line inside or opening a /* */ block.
func goComment(line string) string {
	if strings.HasPrefix(line, "*") || strings.HasPrefix(line, "/*") {
		return line
	}
	if i := strings.Index(line, "//"); i >= 0 {
		return line[i:]
	}
	return ""
}
