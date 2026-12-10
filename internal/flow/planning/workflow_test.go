package planning

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/plan"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

func TestTaskAgentConfigResolvesAgentsAndRunnerOptions(t *testing.T) {
	roster := workflow.LoadRosterDir(filepath.Join("..", "..", "..", "agents"))
	cfg, err := TaskAgentConfig(roster, nil, route.Overlay{}, plan.Task{
		ID: "1.1", Title: "opencode task",
		Route: route.Overlay{Agent: route.AgentOpencode, Runner: route.RunnerServe, Provider: route.ProviderDatabricks},
	})
	if err != nil || cfg.AgentType != workflow.AgentTypeOpencode || cfg.Route.Runner != route.RunnerServe {
		t.Fatalf("opencode TaskAgentConfig = (%+v, %v)", cfg, err)
	}
	if _, err := TaskAgentConfig(roster, nil, route.Overlay{}, plan.Task{
		ID: "1.2", Title: "bad runner",
		Route: route.Overlay{Agent: route.AgentGemini, Runner: route.RunnerServe},
	}); err == nil {
		t.Fatal("expected unsupported runner error for gemini + serve")
	}
}

func writeSamplePlanDoc(t *testing.T) plan.PlanDoc {
	t.Helper()
	planPath := filepath.Join(t.TempDir(), "2026-12-09-sample.md")
	src := "# Plan: Sample\n\n" +
		"- [x] 1.1 — Already done (abcdef1)\n" +
		"- [ ] 1.2 — Parallel A — owns: internal/a/ — agent: copilot\n" +
		"  ```yaml\n  id: \"1.2\"\n  verify: go vet ./internal/a\n  route:\n    agent: copilot\n    runner: pi\n  ```\n" +
		"- [ ] 1.3 — Parallel B — owns: internal/a/sub.go — agent: codex\n" +
		"- [ ] 2.1 — Downstream — after: 1.1, 1.2 — owns: internal/b/\n"
	if err := os.WriteFile(planPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := plan.Read(planPath)
	if err != nil {
		t.Fatalf("Read plan: %v", err)
	}
	return doc
}

func TestPlanNewWorkflowMixedGoroutinesVerifyTickAndSpawn(t *testing.T) {
	doc := writeSamplePlanDoc(t)
	var overlapActive, verified, spawned atomic.Int32
	var sawOverlap atomic.Bool
	runner := func(_ context.Context, _ plan.PlanDoc, task plan.Task, cfg workflow.AgentConfig) (TaskOutcome, error) {
		if task.ID == "1.2" || task.ID == "1.3" {
			if overlapActive.Add(1) > 1 {
				sawOverlap.Store(true)
			}
			time.Sleep(5 * time.Millisecond)
			overlapActive.Add(-1)
		}
		return TaskOutcome{ID: task.ID, Agent: cfg, Status: status.WorkPassed, SHA: "1234567"}, nil
	}
	wf, err := NewWorkflow(doc, runner, WorkflowOptions{
		MaxSlots: 3,
		AutoTick: true,
		Verify:   func(_ context.Context, _ plan.PlanDoc, _ plan.Task, _ TaskOutcome) error { verified.Add(1); return nil },
		Route:    spawnUnfixedRoute(&spawned),
	})
	if err != nil {
		t.Fatalf("NewWorkflow: %v", err)
	}
	st, err := wf.Dispatch(t.Context(), WorkflowState{Doc: doc})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if sawOverlap.Load() || verified.Load() != 1 || spawned.Load() != 1 || len(st.Outcomes) != 3 {
		t.Fatalf("overlap=%v verified=%d spawned=%d outcomes=%d report=%+v", sawOverlap.Load(), verified.Load(), spawned.Load(), len(st.Outcomes), st.Report)
	}
	if st.Outcomes[ids.OrderKey("1.2")].Agent.Route.Runner != route.RunnerPi || !st.Outcomes[ids.OrderKey("1.2")].Verified {
		t.Fatalf("1.2 outcome = %+v", st.Outcomes[ids.OrderKey("1.2")])
	}
	if dagDoc, err := ToDoc(doc, nil, nil, route.Overlay{}); err != nil || len(dagDoc.Stages) != 3 {
		t.Fatalf("ToDoc = (%+v, %v)", dagDoc, err)
	}
}

func spawnUnfixedRoute(spawned *atomic.Int32) TaskRouteFunc {
	return func(_ context.Context, _ WorkflowState, task plan.Task, _ TaskOutcome) (workflow.RouteDecision[WorkflowState], error) {
		if task.ID != "2.1" {
			return workflow.RouteDecision[WorkflowState]{}, nil
		}
		return workflow.RouteDecision[WorkflowState]{
			Spawn: []workflow.GoroutineTask[WorkflowState]{{
				Key: "unfixed-followup",
				Workflow: workflow.FuncWorkflow("unfixed-followup", func(_ context.Context, st WorkflowState) (WorkflowState, error) {
					spawned.Add(1)
					return st, nil
				}),
			}},
		}, nil
	}
}

func TestPlanNewAuthorWorkflowUsesExploreGeminiPlanAndCodex(t *testing.T) {
	roster := workflow.LoadRosterDir(filepath.Join("..", "..", "..", "agents"))
	var mu sync.Mutex
	var agentsRun []string
	rt := workflow.AgentRuntime{
		Base:   subagents.LaunchSpec{Workdir: t.TempDir()},
		Roster: roster,
		Resolve: func(_ context.Context, ov route.Overlay) (route.Resolved, error) {
			ag := cmp.Or(ov.Agent, route.AgentClaude)
			return route.Resolved{
				Agent: ag, Provider: route.ProviderDatabricks, Profile: "dev",
				Login: route.ProviderDatabricks.Login("dev"), Model: cmp.Or(ov.Model, route.ModelID("sonnet")),
				Wire: route.WireAnthropic, Runner: cmp.Or(ov.Runner, route.RunnerPi), Surface: route.SurfaceServing,
			}, nil
		},
		Exec: stubStepExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
			mu.Lock()
			agentsRun = append(agentsRun, spec.AgentType)
			mu.Unlock()
			ans := "notes from " + spec.AgentType
			if spec.AgentType == workflow.AgentTypePlan {
				ans = "# Plan: Demo\n\n- [ ] 1.1 — Do work — owns: internal/a/\n"
			} else if spec.AgentType == workflow.AgentTypeCodex {
				ans = "READY"
			}
			return subagents.Completion{Status: status.DispatchOK, Route: spec.Route, Answer: ans}, nil
		}),
	}
	wf := NewAuthorWorkflow(AuthorOptions{Runtime: rt, DeepResearch: true, Audit: true})
	out, err := wf.Dispatch(t.Context(), AuthorState{Goal: "refactor flow", Targets: []string{"internal/flow"}})
	if err != nil {
		t.Fatalf("AuthorWorkflow.Dispatch: %v", err)
	}
	if out.AuditVerdict != "READY" || len(out.Doc.Tasks) != 1 || out.ScoutNotes["explore"] == "" || out.ScoutNotes["gemini"] == "" {
		t.Fatalf("AuthorState = %+v", out)
	}
	for _, want := range []string{workflow.AgentTypeExplore, workflow.AgentTypeGemini, workflow.AgentTypePlan, workflow.AgentTypeCodex} {
		if !slices.Contains(agentsRun, want) {
			t.Fatalf("agentsRun = %v, missing %s", agentsRun, want)
		}
	}
}

type stubStepExec func(context.Context, subagents.LaunchSpec) (subagents.Completion, error)

func (f stubStepExec) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return f(ctx, spec)
}
