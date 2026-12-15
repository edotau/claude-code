package exec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

func TestFormatTouchedOnlyFormatsDispatchEdits(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	preMessy := "package p\nfunc   Pre( x int )int{return x}\n"
	preFile := filepath.Join(repo, "pre.go")
	if err := os.WriteFile(preFile, []byte(preMessy), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.CreateTemp(t.TempDir(), "events-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	r := &dispatchRun{
		sup:  &Supervisor{},
		spec: subagents.LaunchSpec{Workdir: repo, Tools: true},
		log:  logFile,
	}
	ctx := context.Background()
	r.dirtySnap = analyze.SnapshotDirty(ctx, repo)
	// Simulate a dispatched agent creating a new messy Go file during its run.
	newFile := filepath.Join(repo, "new.go")
	if err := os.WriteFile(newFile, []byte("package p\nfunc   Added( a int )int{return a+1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := r.changed(ctx)
	r.formatTouched(ctx, route.Resolved{Agent: route.AgentClaude, Runner: route.RunnerCLI}, changed)
	if got, _ := os.ReadFile(preFile); string(got) != preMessy {
		t.Fatalf("pre-existing dirty file was modified: %q", string(got))
	}
	if got, _ := os.ReadFile(newFile); !strings.Contains(string(got), "func Added(a int) int { return a + 1 }") {
		t.Fatalf("new.go was not formatted: %q", string(got))
	}
}
