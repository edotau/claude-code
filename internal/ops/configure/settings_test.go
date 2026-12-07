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
