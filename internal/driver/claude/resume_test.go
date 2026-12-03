package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func initResumeRepo(t *testing.T) (cfg, mainDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg = filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	mainDir = filepath.Join(home, "myrepo")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = mainDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return cfg, mainDir
}

func writeResumeTranscript(t *testing.T, cfg, dir, id string) string {
	t.Helper()
	pdir := filepath.Join(cfg, "projects", paths.ProjectSlug(dir))
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","cwd":"` + dir + `","sessionId":"` + id + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(pdir, id+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return pdir
}

func TestSetResumeTargetLiveWorktreeAndOrphan(t *testing.T) {
	cfg, mainDir := initResumeRepo(t)
	store, err := lane.OpenStore(mainDir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	meta, err := store.Create(t.Context(), lane.CreateOptions{Name: "feat-live", SyncSeed: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := "11111111-2222-3333-4444-555555555555"
	orphanID := "66666666-7777-8888-9999-aaaaaaaaaaaa"
	writeResumeTranscript(t, cfg, meta.Path, liveID)
	gonePath := filepath.Join(store.LanesRoot, "feat-gone")
	writeResumeTranscript(t, cfg, gonePath, orphanID)

	t.Chdir(mainDir)
	plan := agent.Plan{Argv: []string{"claude", "--resume", liveID}}
	setResumeTarget(t.Context(), &plan, []string{"--resume", liveID})
	if plan.Lane != "feat-live" || plan.Before == nil {
		t.Fatalf("live resume plan = (lane=%q, before=%v), want feat-live + before", plan.Lane, plan.Before != nil)
	}

	orphanPlan := agent.Plan{Argv: []string{"claude", "--resume", orphanID}}
	setResumeTarget(t.Context(), &orphanPlan, []string{"--resume", orphanID})
	if orphanPlan.Before == nil {
		t.Fatal("orphan resume expected plan.Before to re-home transcript")
	}
	orphanPlan.Before()
	rehomed := filepath.Join(cfg, "projects", paths.ProjectSlug(store.MainDir), orphanID+".jsonl")
	if !paths.IsFile(rehomed) {
		t.Fatalf("orphan transcript not re-homed to %s", rehomed)
	}
}
