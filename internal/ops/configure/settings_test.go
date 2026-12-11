package configure_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/ops/configure"
)

func TestFormatSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"b":1,"a":2}`), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	res, err := configure.Format(path)
	if err != nil || !res.Changed {
		t.Fatalf("Format() = (%+v, %v), want Changed=true", res, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read formatted: %v", err)
	}
	want := "{\n  \"b\": 1,\n  \"a\": 2\n}\n"
	if string(got) != want {
		t.Fatalf("formatted = %q, want %q", got, want)
	}
	if again, err := configure.Format(path); err != nil || again.Changed {
		t.Fatalf("second Format() = (%+v, %v), want Changed=false", again, err)
	}
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := configure.Format(badPath); err == nil {
		t.Fatal("Format(invalid JSON) = nil, want error")
	}
}

func TestFormatSettingsDedupTemplate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	raw := `{"$schema":"https://json.schemastore.org/claude-code-settings.json","feedbackDrafts":"off","outputStyle":"Custom","spinnerTipsEnabled":false,"customKey":1}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := configure.FormatWithOptions(path, configure.FormatOptions{DedupTemplate: true})
	if err != nil || !res.Changed {
		t.Fatalf("FormatWithOptions(dedup) = (%+v, %v)", res, err)
	}
	if len(res.Deduped) != 2 || res.Deduped[0] != "feedbackDrafts" || res.Deduped[1] != "spinnerTipsEnabled" {
		t.Fatalf("Deduped = %v, want [feedbackDrafts spinnerTipsEnabled]", res.Deduped)
	}
	got, _ := os.ReadFile(path)
	for _, keep := range []string{`"$schema"`, `"outputStyle": "Custom"`, `"customKey": 1`} {
		if !contains(string(got), keep) {
			t.Fatalf("dedup dropped %s:\n%s", keep, got)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
