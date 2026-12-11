package vscode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestExpectedInspectAndRepairEndToEnd(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	stateDir := filepath.Join(root, "state")
	home := filepath.Join(root, "home")
	extDir := filepath.Join(home, ".vscode", "extensions")
	agyExtDir := filepath.Join(home, ".antigravity-ide", "extensions")
	seedVSCodeFixtures(t, configDir, stateDir, extDir)
	if err := os.MkdirAll(agyExtDir, 0o755); err != nil {
		t.Fatal(err)
	}

	expected, err := ExpectedExtensions(configDir, stateDir)
	if err != nil || len(expected) != 3 {
		t.Fatalf("ExpectedExtensions = (%+v, %v), want 3 extensions", expected, err)
	}
	before, err := InspectExtensions(home, expected)
	if err != nil || len(before) != 6 {
		t.Fatalf("InspectExtensions(before) = (%+v, %v), want 6 rows across .vscode and .antigravity-ide", before, err)
	}
	for _, row := range before {
		if row.Healthy() {
			t.Fatalf("expected unhealthy before repair: %+v", row)
		}
	}

	repaired, err := RepairExtensions(home, expected)
	if err != nil || len(repaired) != 6 {
		t.Fatalf("RepairExtensions = (%+v, %v), want 6 rows", repaired, err)
	}
	for _, row := range repaired {
		if !row.Healthy() || !row.Repaired {
			t.Fatalf("expected healthy+repaired after RepairExtensions: %+v", row)
		}
	}
	verifyVSCodeIndexAndObsolete(t, extDir, home, expected)
}

func seedVSCodeFixtures(t *testing.T, configDir, stateDir, extDir string) {
	t.Helper()
	manifests := map[string]string{
		"databricks-models":  `{"name":"databricks-models","publisher":"claude-code","version":"0.1.0"}`,
		"agents-view":        `{"name":"agents-view","publisher":"claude-code","version":"0.1.0"}`,
		"claude-code-agents": `{"name":"claude-code-agents","publisher":"edotau","version":"0.1.0"}`,
	}
	for dir, pkg := range manifests {
		full := filepath.Join(configDir, "vscode", dir)
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "package.json"), []byte(pkg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stageDir := filepath.Join(stateDir, "harness", "vscode", "databricks-models")
	if _, err := StageExtension(filepath.Join(configDir, "vscode", "databricks-models"), stageDir, []string{"dev"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	obsolete := `{"claude-code.agents-view-0.1.0":true,"unrelated.ext-1.0.0":true}`
	if err := os.WriteFile(filepath.Join(extDir, ".obsolete"), []byte(obsolete), 0o644); err != nil {
		t.Fatal(err)
	}
	index := `[{"identifier":{"id":"unrelated.ext"},"version":"1.0.0","extraKey":42}]`
	if err := os.WriteFile(filepath.Join(extDir, "extensions.json"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
}

func verifyVSCodeIndexAndObsolete(t *testing.T, extDir, home string, expected []ExtensionResult) {
	t.Helper()
	after, err := InspectExtensions(home, expected)
	if err != nil || len(after) != 6 {
		t.Fatalf("InspectExtensions(after) = (%+v, %v)", after, err)
	}
	for _, row := range after {
		if !row.Healthy() || row.Repaired {
			t.Fatalf("expected steady healthy state on re-inspect: %+v", row)
		}
	}
	obs, err := readObsoleteMap(filepath.Join(extDir, ".obsolete"))
	if err != nil || obs["claude-code.agents-view-0.1.0"] || !obs["unrelated.ext-1.0.0"] {
		t.Fatalf("obsolete map = %+v, err=%v", obs, err)
	}
	raw, err := os.ReadFile(filepath.Join(extDir, "extensions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 4 {
		t.Fatalf("extensions.json entries = %d, err=%v", len(entries), err)
	}
	if entries[0]["extraKey"] != float64(42) {
		t.Fatalf("unrelated extension entry lost unknown field: %+v", entries[0])
	}
}
