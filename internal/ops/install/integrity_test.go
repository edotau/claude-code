package install_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/install"
)

func TestSeedDocumentRewritesHomePath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "alice")
	hookBin := filepath.Join(home, ".local", "bin", ".hookd")
	harnessBin := filepath.Join(home, ".local", "bin", "claude-code")
	raw, err := install.SeedDocument(hookBin, harnessBin, home, []string{"PreToolUse", "Stop"})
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

func TestPlanAndApplySettingsLifecycle(t *testing.T) {
	opts := install.Options{
		Root:        t.TempDir(),
		BinDir:      t.TempDir(),
		ConfigDir:   t.TempDir(),
		Binaries:    []install.Binary{{Cmd: "absent-cmd", Name: "absent-cmd"}},
		SeedContent: []byte("{\"v\":1}\n"),
	}
	steps := install.Apply(t.Context(), opts)
	if len(steps) != 2 || steps[0].Status != install.Absent || steps[1].Status != install.Installed {
		t.Fatalf("initial Apply = %+v, want [absent installed]", steps)
	}
	opts.SeedContent = []byte("{\"v\":2}\n")
	if steps = install.Apply(t.Context(), opts); steps[1].Status != install.Kept {
		t.Fatalf("repeat Apply without Force = %+v, want kept", steps[1])
	}
	opts.Force = true
	if steps = install.Apply(t.Context(), opts); steps[1].Status != install.Failed {
		t.Fatalf("Force Apply without BackupDir = %+v, want failed", steps[1])
	}
	opts.BackupDir = t.TempDir()
	if steps = install.Apply(t.Context(), opts); steps[1].Status != install.Replaced {
		t.Fatalf("Force Apply with BackupDir = %+v, want replaced", steps[1])
	}
	got, err := os.ReadFile(filepath.Join(opts.ConfigDir, "settings.json"))
	if err != nil || string(got) != "{\"v\":2}\n" {
		t.Fatalf("settings.json = (%q, %v), want updated seed", got, err)
	}
	entries, err := os.ReadDir(opts.BackupDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("backups = (%d, %v), want 1 backup file", len(entries), err)
	}
}

func TestPlanAndApplyLinksOwnership(t *testing.T) {
	root, outside, dst := t.TempDir(), t.TempDir(), t.TempDir()
	insideTarget := filepath.Join(root, "inside")
	outsideTarget := filepath.Join(outside, "outside")
	linkPath := filepath.Join(dst, "link")
	steps := install.ApplyLinks(t.Context(), root, []install.Link{{Path: linkPath, Target: insideTarget}}, false)
	if len(steps) != 1 || steps[0].Status != install.Installed {
		t.Fatalf("ApplyLinks(new) = %+v, want installed", steps)
	}
	if got, err := os.Readlink(linkPath); err != nil || got != insideTarget {
		t.Fatalf("Readlink = (%q, %v), want %q", got, err, insideTarget)
	}
	if plan := install.PlanLinks(root, []install.Link{{Path: linkPath, Target: insideTarget}}, false); plan[0].Status != install.Keep {
		t.Fatalf("PlanLinks(same target) = %+v, want keep", plan[0])
	}
	foreignLink := filepath.Join(dst, "foreign")
	if err := os.Symlink(outsideTarget, foreignLink); err != nil {
		t.Fatalf("symlink foreign: %v", err)
	}
	if plan := install.PlanLinks(root, []install.Link{{Path: foreignLink, Target: insideTarget}}, false); plan[0].Status != install.Keep {
		t.Fatalf("PlanLinks(foreign, replace=false) = %+v, want keep", plan[0])
	}
	if plan := install.PlanLinks(root, []install.Link{{Path: foreignLink, Target: insideTarget}}, true); plan[0].Status != install.Replace {
		t.Fatalf("PlanLinks(foreign, replace=true) = %+v, want replace", plan[0])
	}
	dirPath := filepath.Join(dst, "existing-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if plan := install.PlanLinks(root, []install.Link{{Path: dirPath, Target: insideTarget}}, true); plan[0].Status != install.Keep {
		t.Fatalf("PlanLinks(dir, replace=true) = %+v, want keep", plan[0])
	}
}
