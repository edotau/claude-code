package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// Launcher discovery decodes the JSON, so spacing does not matter and a launcher-less record maps to "".
func TestLaunchedNamesDecodesLauncher(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"20261124T000001.000-a.json": `{"launcher":"s1","agent":"codex"}`,
		"20261124T000002.000-b.json": "{\n  \"launcher\": \"s1\",\n  \"agent\": \"codex\"\n}",
		"20261124T000003.000-c.json": `{"agent":"codex"}`,
	}
	for n, body := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var x RecordIndex
	got := x.LaunchedNames(map[string]bool{"s1": true}, time.Time{})
	if len(got) != 2 || got[0].Name != "20261124T000001.000-a.json" || got[1].Name != "20261124T000002.000-b.json" {
		t.Fatalf("LaunchedNames = %+v, want the compact and the indented record", got)
	}
	if l, ok := x.Launchers["20261124T000003.000-c.json"]; !ok || l != "" {
		t.Fatalf("launcher-less record cached as %q (known=%t), want empty and known", l, ok)
	}
}
