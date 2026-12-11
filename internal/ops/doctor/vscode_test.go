package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/vendorcfg/vscode"
)

func TestVSCodeDoctorReportsDriftAndHealthyAfterRepair(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	stateDir := filepath.Join(root, "state")
	home := filepath.Join(root, "home")
	srcDir := filepath.Join(configDir, "vscode", "agents-view")
	extDir := filepath.Join(home, ".vscode", "extensions")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"agents-view","publisher":"claude-code","version":"0.1.0"}`
	if err := os.WriteFile(filepath.Join(srcDir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, ".obsolete"), []byte(`{"claude-code.agents-view-0.1.0":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if !hasCheckName(Default(Options{ConfigDir: configDir, StateDir: stateDir}), "vscode") {
		t.Fatal("doctor.Default must include the vscode registration check")
	}
	ctx := context.Background()
	before := VSCode(configDir, stateDir, home).Run(ctx)
	if len(before) != 1 || before[0].Status != StatusWarn || before[0].FixCommand != "claude-code configure vscode --apply" {
		t.Fatalf("before repair = %+v, want StatusWarn with configure vscode --apply fix", before)
	}

	expected, err := vscode.ExpectedExtensions(configDir, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vscode.RepairExtensions(home, expected); err != nil {
		t.Fatal(err)
	}
	after := VSCode(configDir, stateDir, home).Run(ctx)
	if len(after) != 1 || after[0].Status != StatusOK {
		t.Fatalf("after repair = %+v, want StatusOK", after)
	}
}

func hasCheckName(checks []Check, name string) bool {
	for _, c := range checks {
		if c.Name() == name {
			return true
		}
	}
	return false
}
