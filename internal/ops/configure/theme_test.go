package configure_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/ops/configure"
)

func TestThemePlanApplyRevert(t *testing.T) {
	dir := t.TempDir()
	themeDir, targetDir, backupsDir := filepath.Join(dir, "theme"), filepath.Join(dir, "tool"), filepath.Join(dir, "backups")
	for _, d := range []string{themeDir, targetDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origJSON := []byte("{\"existing\":true,\"theme\":\"old\"}\n")
	origConf := []byte("font-size = 14\ntheme = old\n")
	jsonTarget, confTarget := filepath.Join(targetDir, "gemini.json"), filepath.Join(targetDir, "ghostty.conf")
	for p, data := range map[string][]byte{
		filepath.Join(themeDir, "gemini.json"):  []byte(`{"theme":"solar"}`),
		filepath.Join(themeDir, "ghostty.conf"): []byte("theme = solar\n"),
		jsonTarget:                              origJSON,
		confTarget:                              origConf,
	} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	targets := []configure.ThemeTarget{
		{Source: "gemini.json", Tool: "gemini", Path: jsonTarget, Kind: configure.ThemeKeys},
		{Source: "ghostty.conf", Tool: "ghostty", Path: confTarget, Kind: configure.ThemeLines},
	}
	plan, err := configure.ThemePlan(themeDir, targets)
	if err != nil || len(plan) != 2 || plan[0].Action != configure.ThemeChange || plan[1].Action != configure.ThemeChange {
		t.Fatalf("ThemePlan() = (%+v, %v), want 2 change edits", plan, err)
	}
	res, err := configure.ThemeApply(plan, backupsDir)
	if err != nil || len(res.Backups) != 2 {
		t.Fatalf("ThemeApply() = (%+v, %v), want 2 backups", res, err)
	}
	if again, err := configure.ThemePlan(themeDir, targets); err != nil || again[0].Action != configure.ThemeKeep || again[1].Action != configure.ThemeKeep {
		t.Fatalf("re-plan = (%+v, %v), want 2 keep edits", again, err)
	}
	if err := configure.ThemeRevert(res); err != nil {
		t.Fatalf("ThemeRevert: %v", err)
	}
	gotJSON, _ := os.ReadFile(jsonTarget)
	gotConf, _ := os.ReadFile(confTarget)
	if !bytes.Equal(gotJSON, origJSON) || !bytes.Equal(gotConf, origConf) {
		t.Fatalf("reverted files mismatch: json=%q conf=%q", gotJSON, gotConf)
	}
}
