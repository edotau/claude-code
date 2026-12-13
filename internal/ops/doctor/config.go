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

// Config validates settings.json and agents/*.md typed roster frontmatter without mutating disk.
func Config(configDir string) Check {
	return NewCheck("config", "config", func(_ context.Context) []Finding {
		var out []Finding
		out = append(out, checkJSONFile(filepath.Join(configDir, "settings.json"), "settings.json", false)...)
		out = append(out, checkTemplateRepeats(filepath.Join(configDir, "settings.json"))...)
		out = append(out, checkRosterDir(filepath.Join(configDir, "agents"))...)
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
	var user, tmpl, seeded map[string]json.RawMessage
	if json.Unmarshal(raw, &user) != nil || json.Unmarshal(assets.SettingsTemplate(), &tmpl) != nil {
		return nil
	}
	// assets.UserSettings is what install and every launch seed into the user file, so its keys are no repeat.
	if json.Unmarshal(assets.UserSettings(), &seeded) != nil {
		return nil
	}
	var repeats []string
	for k := range user {
		_, inTmpl := tmpl[k]
		if _, isSeeded := seeded[k]; inTmpl && !isSeeded && k != "$schema" {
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

// CABundle reports when state/certs has PEM/CRT files but lacks a usable corp-ca-bundle.pem and no CA env is set.
func CABundle(stateDir string, vaultEnv map[string]string) Check {
	return NewCheck("ca-bundle", "config", func(_ context.Context) []Finding {
		if hasCAEnv(stateDir, vaultEnv) {
			return nil
		}
		certsDir := filepath.Join(stateDir, "certs")
		entries, err := os.ReadDir(certsDir)
		if err != nil {
			return nil
		}
		expected := filepath.Join(certsDir, "corp-ca-bundle.pem")
		if info, err := os.Stat(expected); err == nil {
			if info.IsDir() || info.Size() == 0 {
				return []Finding{finding(StatusWarn, "corp-ca-bundle.pem is empty or a directory", expected,
					"replace with a non-empty PEM bundle")}
			}
			return []Finding{finding(StatusOK, "corp-ca-bundle.pem present", expected, "")}
		}
		var drifted []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext == ".pem" || ext == ".crt" {
				drifted = append(drifted, e.Name())
			}
		}
		if len(drifted) == 0 {
			return nil
		}
		slices.Sort(drifted)
		return []Finding{finding(
			StatusWarn,
			"state/certs/ has "+strings.Join(drifted, ", ")+" but no corp-ca-bundle.pem",
			certsDir,
			fmt.Sprintf("mv %s %s", filepath.Join(certsDir, drifted[0]), expected),
		)}
	})
}

func hasCAEnv(stateDir string, vaultEnv map[string]string) bool {
	vars := []string{"HARNESS_CA_BUNDLE", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"}
	for _, k := range vars {
		if strings.TrimSpace(os.Getenv(k)) != "" || strings.TrimSpace(vaultEnv[k]) != "" {
			return true
		}
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(stateDir), "settings.json"))
	if err != nil {
		return false
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	for _, k := range vars {
		if strings.TrimSpace(doc.Env[k]) != "" {
			return true
		}
	}
	return false
}
