package install_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/ops/install"
)

func TestPlanAndApplySettingsLifecycle(t *testing.T) {
	opts := install.Options{
		Root:        t.TempDir(),
		BinDir:      t.TempDir(),
		ConfigDir:   t.TempDir(),
		Binaries:    []install.Binary{{Cmd: "absent-cmd", Name: "absent-cmd"}},
		SeedContent: []byte("{\"v\":1}\n"),
	}
	steps := install.Apply(t.Context(), opts)
	if len(steps) != 5 || steps[0].Status != install.Absent || steps[1].Status != install.Installed {
		t.Fatalf("initial Apply = %+v, want [absent installed] and the three index steps", steps)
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
