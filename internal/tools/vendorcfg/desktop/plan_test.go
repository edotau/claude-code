package desktop_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
)

func TestPlanApplyAndRevert(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "claude_desktop_config.json")
	backups := filepath.Join(dir, "backups")
	orig := []byte("{\"theme\":\"dark\",\"mcpServers\":{\"foreign\":{\"command\":\"echo\"}}}\n")
	if err := os.WriteFile(cfgPath, orig, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	desired := []capability.MCPServer{{Name: "owned", Command: "demo-mcp", Args: []string{"--stdio"}}}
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
	if _, err := desktop.Plan(cfgPath, []capability.MCPServer{{Name: "x", Command: "echo"}}, []string{"other"}); err == nil {
		t.Fatal("Plan(unmanaged desired) = nil, want error")
	}
	nonStdio := []capability.MCPServer{{Name: "x", Transport: "http", URL: "https://example.com"}}
	if _, err := desktop.Plan(cfgPath, nonStdio, []string{"x"}); err == nil {
		t.Fatal("Plan(non-stdio) = nil, want error")
	}
	if _, err := desktop.Apply(desktop.ChangePlan{}, desktop.ApplyOptions{BackupsDirectory: t.TempDir()}); err == nil {
		t.Fatal("Apply(zero plan) = nil, want error")
	}
}
