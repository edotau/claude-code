package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// Config validates settings.json and agents/*.md typed roster frontmatter without mutating disk.
func Config(configDir string) Check {
	return NewCheck("config", "config", func(_ context.Context) []Finding {
		var out []Finding
		out = append(out, checkJSONFile(filepath.Join(configDir, "settings.json"), "settings.json", false)...)
		out = append(out, checkTemplateDrift(filepath.Join(configDir, "settings.json"))...)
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

// checkTemplateDrift reports the frozen settings the user file lacks or holds with another value: a session the
// launcher starts gets the template's value from its snapshot, any other session gets the file's.
func checkTemplateDrift(path string) []Finding {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	layers, err := vendorcfg.ClaudeLayers()
	var user, want map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &user) != nil || json.Unmarshal(layers, &want) != nil {
		return nil
	}
	var missing, differs []string
	for k, v := range want {
		have, ok := user[k]
		switch {
		case k == "model" || k == "$schema": // install never writes "model": the /model picker saves there
		case !ok:
			missing = append(missing, k)
		case !covers(k, have, v):
			differs = append(differs, k)
		}
	}
	slices.Sort(missing)
	slices.Sort(differs)
	var out []Finding
	if len(missing) > 0 {
		out = append(out, finding(StatusWarn, "settings.json lacks frozen settings: "+strings.Join(missing, ", "), path,
			"run make install to add them"))
	}
	if len(differs) > 0 {
		out = append(out, finding(StatusWarn, "settings.json differs from the template: "+strings.Join(differs, ", "), path,
			"a launcher session gets the template's value; make internal/assets/settings/template.json and the file agree"))
	}
	if len(out) == 0 {
		out = []Finding{finding(StatusOK, "settings.json holds every frozen setting", "", "")}
	}
	return out
}

// covers reports that layering want over have changes nothing: have already holds every value of want.
func covers(key string, have, want json.RawMessage) bool {
	lower, _ := json.Marshal(map[string]json.RawMessage{key: have})
	upper, _ := json.Marshal(map[string]json.RawMessage{key: want})
	merged, err := assets.MergeSettings(lower, upper)
	var a, b any
	return err == nil && json.Unmarshal(merged, &a) == nil && json.Unmarshal(lower, &b) == nil && reflect.DeepEqual(a, b)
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
	vars := []string{"CLAUDE_CODE_CA_BUNDLE", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"}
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
