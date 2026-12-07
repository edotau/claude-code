package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Config validates settings.json, agents/*.md typed roster frontmatter, and rules/manifest.json without mutating disk.
func Config(configDir string) Check {
	return NewCheck("config", "config", func(_ context.Context) []Finding {
		var out []Finding
		out = append(out, checkJSONFile(filepath.Join(configDir, "settings.json"), "settings.json", false)...)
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
