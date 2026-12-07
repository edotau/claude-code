package instruction_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/instruction"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestLoadManifestValidation(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	writeFile(t, valid, `{"schema":2,"enabled":true,"triggers":[{"commands":["go test"],"sections":["CLAUDE.md#Testing"]}]}`)
	m, err := instruction.LoadManifest(valid)
	if err != nil || m.Schema != 2 || !m.Enabled || len(m.Triggers) != 1 {
		t.Fatalf("LoadManifest valid = (%+v, %v)", m, err)
	}
	badCases := map[string]string{
		"wrong_schema": `{"schema":1}`,
		"neg_budget":   `{"schema":2,"budgets":{"prompt":{"bytes":-1}}}`,
		"bad_tier":     `{"schema":2,"sources":[{"glob":"rules/*.md","tier":"bogus"}]}`,
		"bad_glob":     `{"schema":2,"sources":[{"glob":"["}]}`,
		"empty_cmd":    `{"schema":2,"triggers":[{"commands":[""],"sections":["x"]}]}`,
	}
	for name, body := range badCases {
		p := filepath.Join(dir, name+".json")
		writeFile(t, p, body)
		if _, err := instruction.LoadManifest(p); err == nil {
			t.Errorf("LoadManifest(%s) succeeded, want error", name)
		}
	}
}
