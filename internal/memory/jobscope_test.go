package memory_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// planFixture is a repo whose main has a commit touching a.go, a side-branch commit, a note and a plan of four tasks.
func planFixture(t *testing.T) (work, plan, good, side string) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	work = hosttest.RepoAt(t, filepath.Join(t.TempDir(), "proj"))
	hosttest.WriteRel(t, work, "a.go", "package a\n")
	hosttest.In(t, work, "add", "a.go")
	hosttest.In(t, work, "commit", "-q", "-m", "feat: a")
	good = strings.TrimSpace(hosttest.In(t, work, "rev-parse", "--short=7", "HEAD"))
	hosttest.In(t, work, "switch", "-q", "-c", "side")
	hosttest.WriteRel(t, work, "b.go", "package a\n")
	hosttest.In(t, work, "add", "b.go")
	hosttest.In(t, work, "commit", "-q", "-m", "feat: b")
	side = strings.TrimSpace(hosttest.In(t, work, "rev-parse", "--short=7", "HEAD"))
	hosttest.In(t, work, "switch", "-q", "main")
	hosttest.WriteRel(t, paths.MemoryStoreDir(), "feedback/x.md", "x\n")
	plan = filepath.Join(plans.Home(work), time.Now().Format(time.DateOnly)+"-e2e.md")
	hosttest.WriteRel(t, filepath.Dir(plan), filepath.Base(plan), "# P\n\n- [ ] Phase 1.1 One — owns: a.go\n- [ ] Phase 1.2 Two\n"+
		"- [ ] Phase 1.3 Three — owns: b.go\n- [x] Phase 1.4 Four ("+good+")\n")
	return work, plan, good, side
}

// The typed dream keeps its own proven plan_tasks write and reverts its own unproven one through finish.
func TestDreamPlanTasksKeepProvenRevertUnproven(t *testing.T) {
	work, _, good, side := planFixture(t)
	plan := plans.OpenTasks(work)[0].Plan // the listed spelling, not the temp dir's symlinked one
	answer, err := json.Marshal(memory.Batch{Ops: []memory.Op{{Op: "noop"}}, PlanTasks: []memory.PlanTaskOp{
		{Plan: plan, ID: "Phase 1.1", Action: "done", Sha: good},
		{Plan: plan, ID: "Phase 1.3", Action: "done", Sha: side},
	}})
	if err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, _, _ string) (string, error) {
		memory.AnswerJob(ctx, string(answer))
		return "fake", nil
	}
	var out strings.Builder
	if err := memory.RunDream(memory.DreamRunOptions{CWD: work, Force: true, Out: &out, Run: run}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(plan)
	if !strings.Contains(string(body), "[x] Phase 1.1 One — owns: a.go ("+good+")") || !strings.Contains(string(body), "- [ ] Phase 1.3 Three") ||
		strings.Contains(string(body), "[x] Phase 1.3") || !strings.Contains(out.String(), "plans: kept 1, reverted 1, flagged 0") {
		t.Errorf("own proven kept and own unproven reverted expected; out:\n%s\nplan:\n%s", out.String(), body)
	}
}
