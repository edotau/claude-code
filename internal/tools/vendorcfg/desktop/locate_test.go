package desktop_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
)

func TestLocateAndRead(t *testing.T) {
	dir := t.TempDir()
	loc, err := desktop.Locate(dir)
	if err != nil || loc.Exists || filepath.Base(loc.Path) != "claude_desktop_config.json" {
		t.Fatalf("Locate(empty dir) = (%+v, %v), want Exists=false", loc, err)
	}
	if _, err := desktop.Locate(dir, dir); err == nil {
		t.Fatal("Locate(2 args) = nil, want error")
	}
	if view, err := desktop.Read(loc.Path); err != nil || len(view.Servers) != 0 {
		t.Fatalf("Read(missing) = (%+v, %v), want empty view", view, err)
	}
	raw := `{"theme":"dark","mcpServers":{"srv":{"command":"node","args":["a.js"],"env":{"Z_KEY":"secret-z","A_KEY":"secret-a"}}}}`
	if err := os.WriteFile(loc.Path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if loc, err = desktop.Locate(dir); err != nil || !loc.Exists {
		t.Fatalf("Locate(existing) = (%+v, %v), want Exists=true", loc, err)
	}
	view, err := desktop.Read(loc.Path)
	if err != nil || len(view.Servers) != 1 || !slices.Equal(view.Servers[0].EnvNames, []string{"A_KEY", "Z_KEY"}) {
		t.Fatalf("Read() = (%+v, %v), want sorted EnvNames", view, err)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "secret-a") || strings.Contains(string(encoded), "secret-z") {
		t.Fatalf("View JSON leaked env values: %s", encoded)
	}
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := desktop.Read(badPath); err == nil {
		t.Fatal("Read(non-object JSON) = nil, want error")
	}
}
