package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Config validates settings.json, agents/*.md typed roster frontmatter, and rules/manifest.json without mutating disk.
func Config(configDir string) Check {
	return NewCheck("config", "config", func(_ context.Context) []Finding {
		var out []Finding
		out = append(out, checkJSONFile(filepath.Join(configDir, "settings.json"), "settings.json", false)...)
		out = append(out, checkTemplateRepeats(filepath.Join(configDir, "settings.json"))...)
		out = append(out, checkRosterDir(filepath.Join(configDir, "agents"))...)
		out = append(out, checkJSONFile(filepath.Join(configDir, "rules", "manifest.json"), "rules/manifest.json", true)...)
		return out
	})
}

func checkJSONFile(path, label string, optional bool) []Finding {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if optional {
			return nil
		}
		return []Finding{finding(StatusWarn, label+" missing", path, "run make install to seed settings")}
	}
	if err != nil {
		return []Finding{finding(StatusFail, label+" unreadable", err.Error(), "")}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return []Finding{finding(StatusFail, label+" invalid JSON", err.Error(), "")}
	}
	return []Finding{finding(StatusOK, label+" valid JSON", "", "")}
}

// checkTemplateRepeats reports user settings keys the template also sets: each launch's snapshot holds the template's
// value above the user file, so a repeat only shows a value no new session gets.
func checkTemplateRepeats(path string) []Finding {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var user, tmpl map[string]json.RawMessage
	if json.Unmarshal(raw, &user) != nil || json.Unmarshal(assets.SettingsTemplate(), &tmpl) != nil {
		return nil
	}
	var repeats []string
	for k := range user {
		if _, ok := tmpl[k]; ok && k != "$schema" {
			repeats = append(repeats, k)
		}
	}
	if len(repeats) == 0 {
		return []Finding{finding(StatusOK, "settings.json repeats no template key", "", "")}
	}
	slices.Sort(repeats)
	return []Finding{finding(StatusWarn, "settings.json repeats template keys: "+strings.Join(repeats, ", "), path,
		"edit internal/assets/settings/template.json for these, then remove them from settings.json")}
}

func checkRosterDir(agentsDir string) []Finding {
	if _, err := os.Stat(agentsDir); os.IsNotExist(err) {
		return []Finding{finding(StatusSkip, "agents/ directory absent", agentsDir, "")}
	}
	entries, errs := skilldoc.LoadRoster(agentsDir)
	var out []Finding
	for _, err := range errs {
		out = append(out, finding(StatusFail, "agent roster parse error", err.Error(), ""))
	}
	seen := map[string]string{}
	for _, e := range entries {
		base := filepath.Base(e.Path)
		if probs := e.Validate(); len(probs) > 0 {
			out = append(out, finding(StatusWarn, "roster "+base+": "+strings.Join(probs, ", "), e.Path, ""))
		}
		key := strings.ToLower(strings.TrimSpace(e.Name))
		if key != "" {
			if prev, dup := seen[key]; dup {
				out = append(out, finding(StatusFail, fmt.Sprintf("duplicate roster name %q (%s, %s)", e.Name, prev, base), "", ""))
			}
			seen[key] = base
		}
	}
	st := StatusOK
	if len(out) > 0 {
		st = StatusWarn
	}
	return append([]Finding{finding(st, fmt.Sprintf("%d agent roster definitions checked", len(entries)), "", "")}, out...)
}
