package agents

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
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
