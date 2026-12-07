package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
)

func TestPlanApplyRevertRoundTripAndGuards(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	initial := "// keep comment\n{\n  \"unowned\": true,\n  \"old\": \"remove-me\"\n}\n"
	if err := os.WriteFile(settingsPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	plan, err := Plan(settingsPath, Desired{
		Settings: map[string]any{"managed": "v1"},
		Remove:   []string{"old"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	applied, err := Apply(plan, ApplyOptions{BackupDirectory: filepath.Join(dir, "backups")})
	if err != nil || applied.Backup == nil || len(applied.Changed) != 2 {
		t.Fatalf("Apply = (%+v, %v)", applied, err)
	}
	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := parseSettings(after)
	if err != nil {
		t.Fatalf("parseSettings after Apply: %v", err)
	}
	if !strings.Contains(string(after), "// keep comment") || tree["unowned"] != true || tree["managed"] != "v1" {
		t.Fatalf("unexpected settings after Apply: %v\n%s", tree, after)
	}
	if _, hasOld := tree["old"]; hasOld {
		t.Fatalf("expected removed key 'old' to be absent: %v", tree)
	}

	// Applying a stale plan after the file has changed must fail.
	if _, err := Apply(plan, ApplyOptions{}); err == nil {
		t.Fatal("stale Apply succeeded, want error")
	}
	if err := Revert(*applied.Backup); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	restored, err := os.ReadFile(settingsPath)
	if err != nil || string(restored) != initial {
		t.Fatalf("restored = %q, want %q (err=%v)", string(restored), initial, err)
	}
}

func TestPlanAndRevertErrorRejection(t *testing.T) {
	if _, err := Plan("", Desired{}); err == nil {
		t.Fatal("Plan empty path succeeded, want error")
	}
	inv := reach.Inventory{}
	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := Plan(path, Desired{Models: &inv}); err == nil {
		t.Fatal("Plan Models without PickerKey succeeded, want error")
	}
	if _, err := Plan(path, Desired{Settings: map[string]any{"k": 1}, Remove: []string{"k"}}); err == nil {
		t.Fatal("Plan duplicate key in Settings and Remove succeeded, want error")
	}
	if err := Revert(Backup{}); err == nil {
		t.Fatal("Revert incomplete backup succeeded, want error")
	}
}
