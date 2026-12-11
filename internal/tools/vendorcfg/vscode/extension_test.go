package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageAndLinkDatabricksExtension(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	stageDir := filepath.Join(root, "stage")
	extDir := filepath.Join(root, "home", ".vscode", "extensions")
	agyExtDir := filepath.Join(root, "home", ".antigravity-ide", "extensions")
	if err := os.MkdirAll(filepath.Join(srcDir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyExtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"databricks-models","publisher":"claude-code","version":"0.1.0","contributes":{"languageModelChatProviders":[]}}`
	if err := os.WriteFile(filepath.Join(srcDir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "extension.js"), []byte("// ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := StageExtension(srcDir, stageDir, []string{"dev", "prod", "gw-dev", "dev"})
	if err != nil || res.ID != "claude-code.databricks-models-0.1.0" || len(res.Profiles) != 3 {
		t.Fatalf("StageExtension = (%+v, %v)", res, err)
	}
	raw, err := os.ReadFile(filepath.Join(stageDir, "package.json"))
	if err != nil || !strings.Contains(string(raw), `"[dev] - DBX"`) || !strings.Contains(string(raw), `"[prod] - DBX"`) ||
		!strings.Contains(string(raw), `"[gw-dev] - AI Gateway"`) {
		t.Fatalf("staged package.json missing profile tab labels:\n%s", raw)
	}
	linked, err := LinkExtension(filepath.Join(root, "home"), stageDir, res.ID)
	if err != nil || len(linked) != 2 {
		t.Fatalf("LinkExtension = (%v, %v), want 2 (.vscode and .antigravity-ide)", linked, err)
	}
	for _, link := range linked {
		if target, err := os.Readlink(link); err != nil || target != stageDir {
			t.Fatalf("Readlink(%s) = (%q, %v), want %q", link, target, err, stageDir)
		}
	}
}
