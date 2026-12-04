package desktop_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/desktop"
	"github.com/edotau/claude-code/internal/tools/mcp"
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

func TestPlanApplyAndRevert(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "claude_desktop_config.json")
	backups := filepath.Join(dir, "backups")
	orig := []byte("{\"theme\":\"dark\",\"mcpServers\":{\"foreign\":{\"command\":\"echo\"}}}\n")
	if err := os.WriteFile(cfgPath, orig, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	desired := []mcp.ServerConfig{{Name: "owned", Command: "demo-mcp", Args: []string{"--stdio"}}}
	plan, err := desktop.Plan(cfgPath, desired, []string{"owned"})
	if err != nil || len(plan.Edits()) != 1 || plan.Edits()[0].Action != desktop.Add {
		t.Fatalf("Plan() = (%+v, %v), want 1 Add edit", plan.Edits(), err)
	}
	backup, err := desktop.Apply(plan, desktop.ApplyOptions{BackupsDirectory: backups})
	if err != nil || backup.Path == "" {
		t.Fatalf("Apply() = (%+v, %v), want backup", backup, err)
	}
	view, err := desktop.Read(cfgPath)
	if err != nil || len(view.Servers) != 2 {
		t.Fatalf("Read after Apply = (%+v, %v), want foreign + owned", view, err)
	}
	if raw, _ := os.ReadFile(cfgPath); !strings.Contains(string(raw), `"theme"`) {
		t.Fatalf("Apply dropped foreign top-level key: %s", raw)
	}
	if _, err := desktop.Apply(plan, desktop.ApplyOptions{BackupsDirectory: backups}); err == nil {
		t.Fatal("stale Apply() = nil, want error")
	}
	if err := desktop.Revert(backup); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if got, _ := os.ReadFile(cfgPath); !bytes.Equal(got, orig) {
		t.Fatalf("after Revert = %q, want %q", got, orig)
	}
}

func TestPlanRejectsInvalidInputs(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	if _, err := desktop.Plan(cfgPath, nil, []string{" "}); err == nil {
		t.Fatal("Plan(empty managed name) = nil, want error")
	}
	if _, err := desktop.Plan(cfgPath, []mcp.ServerConfig{{Name: "x", Command: "echo"}}, []string{"other"}); err == nil {
		t.Fatal("Plan(unmanaged desired) = nil, want error")
	}
	nonStdio := []mcp.ServerConfig{{Name: "x", Transport: "http", URL: "https://example.com"}}
	if _, err := desktop.Plan(cfgPath, nonStdio, []string{"x"}); err == nil {
		t.Fatal("Plan(non-stdio) = nil, want error")
	}
	if _, err := desktop.Apply(desktop.ChangePlan{}, desktop.ApplyOptions{BackupsDirectory: t.TempDir()}); err == nil {
		t.Fatal("Apply(zero plan) = nil, want error")
	}
}
