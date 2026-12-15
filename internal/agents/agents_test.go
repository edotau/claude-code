package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/verb"
)

func writeTestRosterDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	explore := "---\nname: Explore\ndescription: Custom scout\nmodel: custom-haiku\nprovider: anthropic\npool: native\nreadOnly: true\n---\nbody\n"
	gemini := "---\nname: gemini\ndescription: Wrapper\nmodel: haiku\nomitClaudeMd: true\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "Explore.md"), []byte(explore), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gemini.md"), []byte(gemini), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"codex.md", "---\nname: codex\ndescription: Reviewer\nmodel: haiku\nomitClaudeMd: true\n---\nbody\n"},
		{"opencode.md", "---\nname: opencode\ndescription: Implementer\nmodel: haiku\nomitClaudeMd: true\n---\nbody\n"},
		{"Plan.md", "---\nname: Plan\ndescription: Architect\nmodel: inherit\n---\nbody\n"},
	} {
		if err := os.WriteFile(filepath.Join(dir, pair[0]), []byte(pair[1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLookupRosterRole(t *testing.T) {
	agentsDir := writeTestRosterDir(t)
	got := lookupRosterRole(agentsDir, "Explore")
	if got == nil || got.Name != "Explore" || got.Model != "custom-haiku" || !got.ReadOnly {
		t.Fatalf("lookupRosterRole(Explore) = %+v", got)
	}
	if gotLower := lookupRosterRole(agentsDir, "explore"); gotLower == nil || gotLower.Name != "Explore" {
		t.Fatalf("lookupRosterRole(explore) = %+v", gotLower)
	}
	for role, want := range map[string]string{
		"reviewer": "codex", "researcher": "gemini", "implementer": "opencode", "architect": "Plan",
	} {
		if entry := lookupRosterRole(agentsDir, role); entry == nil || entry.Name != want {
			t.Fatalf("lookupRosterRole(%q) = %+v, want %q", role, entry, want)
		}
	}
	if missing := lookupRosterRole(agentsDir, "unknown"); missing != nil {
		t.Fatalf("lookupRosterRole(unknown) = %+v, want nil", missing)
	}
}

func TestSingleDispatchRosterPropagation(t *testing.T) {
	agentsDir := writeTestRosterDir(t)
	var df dispatchFlags
	pos, code := verb.ParseFlags(newDispatchFlagSet(&df), []string{
		"--agent-type", "explore", "--agents-dir", agentsDir, "find symbols",
	}, verb.IO{Err: &bytes.Buffer{}}, verb.UsageLine(agentsDispatchLine))
	if code != -1 || resolveDispatchTask(&df, pos, verb.IO{Err: &bytes.Buffer{}}) != -1 {
		t.Fatalf("single-task parse/resolve failed")
	}
	if df.agentType != "Explore" || df.agent != "claude" || df.rf.Model != "custom-haiku" || df.rf.Provider != "anthropic" || df.rf.Pool != "native" {
		t.Fatalf("single-task roster flags = %+v", df)
	}
	childArgs := buildChildDispatchArgs(df, "20261208T120000.000-claude", t.TempDir())
	if !slices.Contains(childArgs, "--agent-type") || !slices.Contains(childArgs, "Explore") || !slices.Contains(childArgs, agentsDir) {
		t.Fatalf("childArgs missing agent-type/agents-dir: %v", childArgs)
	}

	var dfOverride dispatchFlags
	pos, code = verb.ParseFlags(newDispatchFlagSet(&dfOverride), []string{
		"--agent", "codex", "--model", "sonnet", "--agent-type", "gemini", "--agents-dir", agentsDir, "task",
	}, verb.IO{Err: &bytes.Buffer{}}, verb.UsageLine(agentsDispatchLine))
	if code != -1 || resolveDispatchTask(&dfOverride, pos, verb.IO{Err: &bytes.Buffer{}}) != -1 {
		t.Fatalf("override parse/resolve failed")
	}
	if dfOverride.agent != "codex" || dfOverride.rf.Model != "sonnet" || dfOverride.agentType != "gemini" {
		t.Fatalf("override flags overwritten: %+v", dfOverride)
	}

	briefPath := filepath.Join(t.TempDir(), "brief.yaml")
	if err := os.WriteFile(briefPath, []byte("agent_type: Explore\ngoal: inspect\nread_only: true\ndone_check: go test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dfBrief dispatchFlags
	pos, code = verb.ParseFlags(newDispatchFlagSet(&dfBrief), []string{
		"--brief", briefPath, "--agents-dir", agentsDir,
	}, verb.IO{Err: &bytes.Buffer{}}, verb.UsageLine(agentsDispatchLine))
	if code != -1 || resolveDispatchTask(&dfBrief, pos, verb.IO{Err: &bytes.Buffer{}}) != -1 {
		t.Fatalf("single-brief parse/resolve failed")
	}
	if dfBrief.agentType != "Explore" || dfBrief.rf.Model != "custom-haiku" {
		t.Fatalf("single-brief roster = %+v", dfBrief)
	}
}

func TestMultiBriefRosterAgentTypePropagation(t *testing.T) {
	agentsDir := writeTestRosterDir(t)
	dir := t.TempDir()
	briefExplore := filepath.Join(dir, "a.yaml")
	briefPlain := filepath.Join(dir, "b.yaml")
	if err := os.WriteFile(briefExplore, []byte("agent_type: Explore\ngoal: scan\nread_only: true\ndone_check: ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(briefPlain, []byte("goal: research\nread_only: true\ndone_check: ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	df := dispatchFlags{
		briefs:    briefFlag{briefExplore, briefPlain},
		agentsDir: agentsDir,
		role:      "gemini",
	}
	_, flat, err := loadMultiBriefGroups(df, agentsDir, dir, verb.IO{Err: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("loadMultiBriefGroups: %v", err)
	}
	if len(flat) != 2 {
		t.Fatalf("len(flat) = %d, want 2", len(flat))
	}
	if flat[0].AgentType != "Explore" || flat[0].Route.Model != "custom-haiku" || !flat[0].ReadOnly {
		t.Fatalf("brief[0] = %+v", flat[0])
	}
	if flat[1].AgentType != "gemini" || flat[1].Route.Agent != route.AgentGemini || flat[1].Route.Model != "" {
		t.Fatalf("brief[1] = %+v", flat[1])
	}
}

func TestDispatchRosterAcrossTiers(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(DispatchIDEnv, "")
	for _, agent := range []string{"gemini", "opencode", "copilot"} {
		for _, tools := range []bool{false, true} {
			df := dispatchFlags{agent: agent, tools: tools}
			df.rf.Runner = "pi"
			if err := applySubtree(t.Context(), &df); err != nil {
				t.Fatal(err)
			}
			wantAgent, wantRunner := agent, "pi"
			if tools {
				wantAgent, wantRunner = "opencode", "serve"
			}
			if df.agent != wantAgent || df.rf.Runner != wantRunner || df.agentType != agent {
				t.Fatalf("%s tools=%t got %s/%s label %q", agent, tools, df.agent, df.rf.Runner, df.agentType)
			}
			child := askedRoute(df)
			if child.agent != agent || child.agentType != agent || child.rf.Runner != "pi" {
				t.Fatalf("detached %s got %s/%s label %q", agent, child.agent, child.rf.Runner, child.agentType)
			}
		}
	}
}

func TestDispatchRenderersPreserveAgentTypeAndServedModel(t *testing.T) {
	r := route.Resolved{
		Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "user-prod",
		Model: "claude-haiku-5-5", Served: "databricks-claude-haiku-5-5", Runner: route.RunnerPi,
	}
	d := &subagents.Dispatch{
		Schema: 2, ID: ids.DispatchID("20261211T050000.000-claude"), Status: status.DispatchOK,
		AgentType: "Explore", Route: r, Time: time.Now(), DurationMS: 1200,
	}
	var statusBuf, rowsBuf, resBuf, bgBuf bytes.Buffer
	formatAgentsStatusRow(&statusBuf, d)
	renderDispatchRows(verb.IO{Out: &rowsBuf}, []dispatchRow{{ID: string(d.ID), Status: string(d.Status), Dispatch: d}}, "text", dispatchEndedOK)
	renderDispatchResult(verb.IO{Out: &resBuf}, dispatchResult{Dispatch: d, Output: "ok"}, "text")
	writeBGReport(verb.IO{Out: &bgBuf}, bgDispatchReport{
		ID: d.ID, Agent: r.Agent, AgentType: "Explore", Model: route.ModelID(r.DisplayModel()), Status: "running", PID: 42,
	}, "text")
	for name, out := range map[string]string{
		"status": statusBuf.String(), "rows": rowsBuf.String(), "result": resBuf.String(), "bg": bgBuf.String(),
	} {
		if !strings.Contains(out, "Explore") || !strings.Contains(out, "databricks-claude-haiku-5-5") {
			t.Fatalf("%s = %q, want Explore + databricks-claude-haiku-5-5", name, out)
		}
	}
	if span := dispatchNodeSpan(&tree.Node{Dispatch: d}, time.Now()); span.Kind != "Explore[databricks-claude-haiku-5-5]" {
		t.Fatalf("dispatchNodeSpan.Kind = %q", span.Kind)
	}
	if row := dispatchRowOf(d, 0, time.Now()); row.Agent != "Explore" || row.Model != "databricks-claude-haiku-5-5" {
		t.Fatalf("dispatchRowOf = %+v", row)
	}
	assertStartedStreamAgentType(t, d.ID, r)
}

func assertStartedStreamAgentType(t *testing.T, id ids.DispatchID, r route.Resolved) {
	t.Helper()
	var streamBuf bytes.Buffer
	df := dispatchFlags{agentType: "Explore", dispatchID: string(id)}
	df.rf.Format = dispatchStream
	preview := dispatchPreview{Plan: route.RoutePlan{Hops: []route.Hop{{Route: r}}}}
	_ = startDispatchStream(t.Context(), verb.IO{Out: &streamBuf, Err: &bytes.Buffer{}}, &df, preview)
	firstLine, _, _ := strings.Cut(streamBuf.String(), "\n")
	var line dispatchStreamLine
	if err := json.Unmarshal([]byte(firstLine), &line); err != nil {
		t.Fatalf("unmarshal started line: %v", err)
	}
	if line.Dispatch == nil || line.Dispatch.AgentType != "Explore" || line.Dispatch.Route.DisplayModel() != "databricks-claude-haiku-5-5" {
		t.Fatalf("started dispatch = %+v", line.Dispatch)
	}
}
