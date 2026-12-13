package install_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/install"
)

func TestSeedDocumentRewritesHomePath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "alice")
	hookBin := filepath.Join(home, ".local", "bin", ".hookd")
	harnessBin := filepath.Join(home, ".local", "bin", "claude-code")
	raw, err := install.SeedDocument(install.Seed{HookBin: hookBin, HarnessBin: harnessBin, Home: home, Events: []string{"PreToolUse", "Stop"}})
	if err != nil {
		t.Fatalf("SeedDocument: %v", err)
	}
	if strings.Contains(string(raw), "alice") {
		t.Fatalf("SeedDocument leaked home username: %s", raw)
	}
	var doc struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal seed: %v", err)
	}
	if !strings.Contains(doc.StatusLine.Command, "$HOME/") || !strings.HasSuffix(doc.StatusLine.Command, " statusline") {
		t.Fatalf("statusLine command = %q, want $HOME prefix and statusline suffix", doc.StatusLine.Command)
	}
	if len(doc.Hooks["PreToolUse"]) != 1 || len(doc.Hooks["Stop"]) != 1 {
		t.Fatalf("hooks = %+v, want PreToolUse and Stop entries", doc.Hooks)
	}
}
