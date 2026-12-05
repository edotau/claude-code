package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestLocateAndBuildPickerInvariants(t *testing.T) {
	if _, err := Locate(Locations{OS: "linux"}); err == nil {
		t.Fatal("Locate without Home succeeded, want error")
	}
	if _, err := Locate(Locations{OS: "plan9", Home: t.TempDir()}); err == nil {
		t.Fatal("Locate unsupported OS succeeded, want error")
	}

	home, cfg := t.TempDir(), t.TempDir()
	stableDir := filepath.Join(cfg, "Code", "User")
	if err := os.MkdirAll(stableDir, 0o700); err != nil {
		t.Fatal(err)
	}
	locs, err := Locate(Locations{OS: "linux", Home: home, Config: cfg})
	if err != nil || len(locs) != 4 || !locs[0].Exists || locs[0].Directory != stableDir {
		t.Fatalf("Locate = (%+v, %v)", locs, err)
	}

	login := route.ProviderID("prov-a").Login("prof-1")
	inv := reach.Inventory{
		Entries: []reach.ReachEntry{
			{Agent: "claude", Provider: "prov-b", Profile: "prof-1", Model: "m-2", Wire: route.WireAnthropic},
			{Agent: "claude", Provider: "prov-a", Profile: "prof-1", Model: "m-1", Wire: route.WireOpenAI},
			{Agent: "codex", Provider: "prov-a", Profile: "prof-1", Model: "m-1", Wire: route.WireOpenAI},
		},
		Served: map[route.LoginID][]reach.ServedModel{
			login: {{ID: "m-1", Wire: route.WireOpenAI, ContextWindow: 128000, MaxOutput: 8192}},
		},
	}
	picker := BuildPicker(inv)
	if len(picker) != 2 || picker[0].Provider != "prov-a" || picker[0].ContextWindow != 128000 || picker[0].MaxOutputTokens != 8192 {
		t.Fatalf("BuildPicker = %+v", picker)
	}
}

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

func TestStageAndLinkDatabricksExtension(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	stageDir := filepath.Join(root, "stage")
	extDir := filepath.Join(root, "home", ".vscode", "extensions")
	if err := os.MkdirAll(filepath.Join(srcDir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"databricks-models","publisher":"claude-code","version":"0.1.0","contributes":{"languageModelChatProviders":[]}}`
	if err := os.WriteFile(filepath.Join(srcDir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "extension.js"), []byte("// ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := StageExtension(srcDir, stageDir, []string{"dev", "prod", "dev"})
	if err != nil || res.ID != "claude-code.databricks-models-0.1.0" || len(res.Profiles) != 2 {
		t.Fatalf("StageExtension = (%+v, %v)", res, err)
	}
	raw, err := os.ReadFile(filepath.Join(stageDir, "package.json"))
	if err != nil || !strings.Contains(string(raw), `"[dev] - DBX"`) || !strings.Contains(string(raw), `"[prod] - DBX"`) {
		t.Fatalf("staged package.json missing profile tab labels:\n%s", raw)
	}
	linked, err := LinkExtension(filepath.Join(root, "home"), stageDir, res.ID)
	if err != nil || len(linked) != 1 {
		t.Fatalf("LinkExtension = (%v, %v)", linked, err)
	}
	if target, err := os.Readlink(linked[0]); err != nil || target != stageDir {
		t.Fatalf("Readlink(%s) = (%q, %v), want %q", linked[0], target, err, stageDir)
	}
}
