package doctor

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
)

func TestConfigCheckValidatesSettingsAndRoster(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir) // no machine fragment: the frozen settings are the template alone
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), assets.SettingsTemplate(), 0o600); err != nil {
		t.Fatal(err)
	}
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	good := "---\nname: claude\ndescription: General worker\nmaxTurns: 250\n---\n\n# claude\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "claude.md"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := Run(t.Context(), []Check{Config(dir)}, time.Second)
	if rep.Totals[StatusFail] != 0 || rep.Totals[StatusWarn] != 0 {
		t.Fatalf("Config(valid) = %+v, want 0 fail/warn", rep.Findings)
	}

	if err := os.WriteFile(filepath.Join(agentsDir, "dup.md"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := Run(t.Context(), []Check{Config(dir)}, time.Second)
	if bad.Totals[StatusFail] == 0 {
		t.Fatalf("Config(duplicate roster name) = %+v, want StatusFail", bad.Findings)
	}
}
