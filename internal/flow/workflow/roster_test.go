package workflow_test

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func testResolveOverlay(mu *sync.Mutex, overlays *[]route.Overlay) func(context.Context, route.Overlay) (route.Resolved, error) {
	return func(_ context.Context, ov route.Overlay) (route.Resolved, error) {
		mu.Lock()
		*overlays = append(*overlays, ov)
		mu.Unlock()
		ag := cmp.Or(ov.Agent, route.AgentClaude)
		return route.Resolved{
			Agent:    ag,
			Provider: cmp.Or(ov.Provider, route.ProviderAnthropic),
			Profile:  cmp.Or(ov.Profile, route.ProfileID("test")),
			Login:    cmp.Or(ov.Provider, route.ProviderAnthropic).Login("test"),
			Model:    cmp.Or(ov.Model, route.ModelID("resolved-default")),
			Wire:     route.WireAnthropic,
			Runner:   cmp.Or(ov.Runner, route.RunnerPi),
			Surface:  route.SurfaceDirect,
			Direct:   true,
		}, nil
	}
}

func captureExecutor(mu *sync.Mutex, specs *[]subagents.LaunchSpec) stubExec {
	return func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
		mu.Lock()
		*specs = append(*specs, spec)
		mu.Unlock()
		return subagents.Completion{
			Trace:  spec.Trace,
			Status: status.DispatchOK,
			Answer: `{"status":"DONE","summary":"ok","unfixed":[]}`,
		}, nil
	}
}

func TestEngineRosterFieldSetsAgentTypeAndRoute(t *testing.T) {
	var mu sync.Mutex
	var specs []subagents.LaunchSpec
	var overlays []route.Overlay
	doc := &skilldoc.Doc{
		Name: "roster-inline",
		Stages: []skilldoc.Stage{
			{Key: "scout", Kind: skilldoc.StageAgent, Performer: "Explore", Prose: "scan"},
			{Key: "research", Kind: skilldoc.StageAgent, Needs: []string{"scout"}, Route: route.Overlay{Agent: route.AgentGemini}, Prose: "check"},
		},
	}
	eng := &workflow.Engine{
		Base:    subagents.LaunchSpec{Workdir: t.TempDir()},
		Resolve: testResolveOverlay(&mu, &overlays),
		Roster: subagents.Roster{
			{Name: "Explore", Description: "Scout", Model: "haiku", Provider: "anthropic", Pool: "claude", ReadOnly: true},
			{Name: "gemini", Description: "Wrapper", Model: "haiku", OmitClaudeMd: true},
		},
	}
	rep, err := eng.Run(t.Context(), doc, nil, captureExecutor(&mu, &specs))
	if err != nil || rep.Status != status.WorkPassed || len(specs) != 2 {
		t.Fatalf("Engine.Run = (%+v, %v), specs=%d", rep, err, len(specs))
	}
	if specs[0].AgentType != "Explore" || specs[0].Route.Agent != route.AgentClaude || specs[0].Route.Model != "haiku" || overlays[0].Pool != "claude" {
		t.Fatalf("stage 0 spec = %+v, overlay = %+v", specs[0], overlays[0])
	}
	if specs[1].AgentType != "gemini" || specs[1].Route.Agent != route.AgentGemini || overlays[1].Model != "" {
		t.Fatalf("stage 1 spec = %+v, overlay = %+v", specs[1], overlays[1])
	}
}

func writeWorkflowRosterDir(t *testing.T) string {
	t.Helper()
	agentsDir := t.TempDir()
	exploreMD := "---\nname: Explore\ndescription: Custom scout\nmodel: custom-haiku\nprovider: anthropic\npool: native\nreadOnly: true\n---\nbody\n"
	codexMD := "---\nname: codex\ndescription: Custom codex\nmodel: gpt-5.4\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "Explore.md"), []byte(exploreMD), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "codex.md"), []byte(codexMD), 0o600); err != nil {
		t.Fatal(err)
	}
	return agentsDir
}

func TestEngineAgentsDirLoadsRosterAndInheritsDefaults(t *testing.T) {
	agentsDir := writeWorkflowRosterDir(t)
	var mu sync.Mutex
	var specs []subagents.LaunchSpec
	var overlays []route.Overlay
	doc := &skilldoc.Doc{
		Name: "roster-dir",
		Stages: []skilldoc.Stage{
			{Key: "scout", Kind: skilldoc.StageAgent, Performer: "Explore", Prose: "scan"},
			{Key: "other", Kind: skilldoc.StageAgent, Needs: []string{"scout"}, Route: route.Overlay{Agent: route.AgentCopilot}, Prose: "other"},
		},
	}
	eng := &workflow.Engine{
		Base:      subagents.LaunchSpec{Workdir: t.TempDir()},
		AgentsDir: agentsDir,
		Resolve:   testResolveOverlay(&mu, &overlays),
	}
	rep, err := eng.Run(t.Context(), doc, nil, captureExecutor(&mu, &specs))
	if err != nil || rep.Status != status.WorkPassed || len(specs) != 2 {
		t.Fatalf("Engine.Run = (%+v, %v), specs=%d", rep, err, len(specs))
	}
	if specs[0].AgentType != "Explore" || specs[0].Route.Agent != route.AgentClaude || specs[0].Route.Model != "custom-haiku" || overlays[0].Pool != "native" {
		t.Fatalf("scout spec = %+v, overlay = %+v", specs[0], overlays[0])
	}
	if specs[1].AgentType != "copilot" || specs[1].Route.Agent != route.AgentCopilot {
		t.Fatalf("fallback spec = %+v", specs[1])
	}
}

func TestEngineAgentsDirBaseAgentTypeFallback(t *testing.T) {
	agentsDir := writeWorkflowRosterDir(t)
	var mu sync.Mutex
	var specs []subagents.LaunchSpec
	var overlays []route.Overlay
	doc := &skilldoc.Doc{
		Name:   "roster-base-agent-type",
		Stages: []skilldoc.Stage{{Key: "work", Kind: skilldoc.StageAgent, ReadOnly: true, Prose: "do work"}},
	}
	eng := &workflow.Engine{
		Base:      subagents.LaunchSpec{Workdir: t.TempDir(), AgentType: "codex"},
		AgentsDir: agentsDir,
		Resolve:   testResolveOverlay(&mu, &overlays),
	}
	rep, err := eng.Run(t.Context(), doc, nil, captureExecutor(&mu, &specs))
	if err != nil || rep.Status != status.WorkPassed || len(specs) != 1 {
		t.Fatalf("Engine.Run base = (%+v, %v), specs=%d", rep, err, len(specs))
	}
	if specs[0].AgentType != "codex" || specs[0].Route.Agent != route.AgentCodex || specs[0].Route.Model != "gpt-5.4" {
		t.Fatalf("base agent_type spec = %+v", specs[0])
	}
}
