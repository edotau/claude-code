package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

type stubReviewQuerier struct{}

func (stubReviewQuerier) Query(_ context.Context, _ graph.Query) (graph.Result, error) {
	return graph.Result{Check: &graph.CheckReport{Complete: true}}, nil
}

func initReviewTestRepo(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-q", "-m", "base")
	base := runGit("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nfunc F() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-q", "-m", "head")
	return dir, base, runGit("rev-parse", "HEAD")
}

func TestReviewerAgentConfigMapsFamiliesAndRunners(t *testing.T) {
	roster := workflow.LoadRosterDir(filepath.Join("..", "..", "..", "agents"))
	codex := ReviewerAgentConfig(roster, nil, "gpt", route.Overlay{Runner: route.RunnerPi, Pool: route.PoolDatabricks})
	if codex.AgentType != workflow.AgentTypeCodex || codex.Route.Agent != route.AgentCodex || !codex.ReadOnly || codex.Route.Runner != route.RunnerPi {
		t.Fatalf("codex ReviewerAgentConfig = %+v", codex)
	}
	oc := ReviewerAgentConfig(roster, nil, "opencode", route.Overlay{Runner: route.RunnerServe})
	if oc.AgentType != workflow.AgentTypeOpencode || !slices.Contains(oc.AvailableRunners, route.RunnerServe) {
		t.Fatalf("opencode ReviewerAgentConfig = %+v", oc)
	}
	cop := ReviewerAgentConfig(roster, nil, "copilot", route.Overlay{Runner: route.RunnerSDK})
	if cop.AgentType != workflow.AgentTypeCopilot || !slices.Contains(cop.AvailableRunners, route.RunnerSDK) {
		t.Fatalf("copilot ReviewerAgentConfig = %+v", cop)
	}
}

func TestReviewNewWorkflowComposesSequentialParallelLoopAndEvents(t *testing.T) {
	repo, base, head := initReviewTestRepo(t)
	var events []workflow.StreamEvent
	var mu sync.Mutex
	ctx := workflow.WithEventEmitter(t.Context(), func(ev workflow.StreamEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	exec := reviewerFunc(func(_ context.Context, p ReviewPrompt) (ReviewOutput, error) {
		return ReviewOutput{Family: p.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
	})
	cfg := Config{
		Repo: repo, Base: base, Head: head, AuthorFamily: "claude",
		Families: []string{"gpt", "gemini"}, Rounds: 2, Bar: status.SeverityMedium,
		StateDir: t.TempDir(), Querier: stubReviewQuerier{}, Exec: exec,
	}
	wf := NewWorkflow(cfg)
	st, err := wf.Dispatch(ctx, RunState{Config: cfg})
	if err != nil {
		t.Fatalf("NewWorkflow.Dispatch error: %v", err)
	}
	if len(st.Ledger.Rounds) != 2 || st.Ledger.Rounds[1].Verdict != status.ReviewShip {
		t.Fatalf("rounds = %+v, want 2 SHIP rounds", st.Ledger.Rounds)
	}
	if stats := wf.Stats(); stats.ExecutionCount != 1 || stats.Path != "review" {
		t.Fatalf("wf.Stats() = %+v", stats)
	}
	if len(events) == 0 {
		t.Fatal("expected workflow StreamEvents emitted by review.NewWorkflow")
	}
}
