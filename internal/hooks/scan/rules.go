package scan

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// Rule is one settings.json permissions row: Tool alone covers every call of that tool, Tool(Arg) narrows it.
type Rule struct {
	Tool string
	Arg  string
	Row  string // the row as written, cited back in the verdict
}

// Lists are the three settings.json permission lists; no other source feeds a verdict.
type Lists struct {
	Deny    []Rule
	Ask     []Rule
	Allow   []Rule
	Skipped []string // rows in neither the Tool nor the Tool(arg) shape
}

type settingsDoc struct {
	Permissions struct {
		Allow []string `json:"allow"`
		Ask   []string `json:"ask"`
		Deny  []string `json:"deny"`
	} `json:"permissions"`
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
	var out Lists
	out.Deny, out.Skipped = parseRows(doc.Permissions.Deny, out.Skipped)
	out.Ask, out.Skipped = parseRows(doc.Permissions.Ask, out.Skipped)
	out.Allow, out.Skipped = parseRows(doc.Permissions.Allow, out.Skipped)
	return out, nil
}

func parseRows(rows, skipped []string) ([]Rule, []string) {
	rules := make([]Rule, 0, len(rows))
	for _, row := range rows {
		rule, ok := ParseRule(row)
		if !ok {
			skipped = append(skipped, row)
			continue
		}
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
