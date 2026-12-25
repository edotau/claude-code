package vendorcfg

import (
	"strings"
	"testing"
)

func TestProjectInstructionAndRule(t *testing.T) {
	in := []byte("# CLAUDE.md\n\nFollow rules.\n")
	out := ProjectInstruction(in, []byte("---\nscope: global\n---\n\n# Core\n\nCore rule.\n"))
	if !strings.Contains(string(out), "# CLAUDE.md") || !strings.Contains(string(out), "# Core") || strings.Contains(string(out), "scope:") {
		t.Fatalf("ProjectInstruction = %q", string(out))
	}

	rule, ok, err := ProjectAntigravityRule("hooks", []byte("# Hooks\n\nNever add restriction hooks.\n"), []string{"cmd/hookd/**", "internal/hooks/**"}, false)
	if err != nil || !ok {
		t.Fatalf("ProjectAntigravityRule = ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(rule), "trigger: glob") || !strings.Contains(string(rule), "**/cmd/hookd/**") {
		t.Fatalf("rule = %s", string(rule))
	}

	oversized := []byte(strings.Repeat("x", antigravityRuleLimit+100))
	if _, ok, err := ProjectAntigravityRule("big", oversized, nil, false); err != nil || ok {
		t.Fatalf("oversized rule = ok=%v err=%v; want skipped", ok, err)
	}
}

func TestProjectSubagentTargets(t *testing.T) {
	raw := []byte("---\nname: codex\ndescription: Relay tasks to Codex CLI\ntools: [Bash, Read, Agent]\n---\n\n# codex\n\nRun claude-code agents dispatch.\n")
	file, agy, err := ProjectSubagent("antigravity", "codex", raw)
	if err != nil || file != "codex.md" {
		t.Fatalf("antigravity = (%q, %v)", file, err)
	}
	text := string(agy)
	if !strings.Contains(text, "run_command") || !strings.Contains(text, "read_file") || strings.Contains(text, "Bash") {
		t.Fatalf("antigravity subagent has unmapped tools:\n%s", text)
	}

	tomlFile, codex, err := ProjectSubagent("codex", "claude", raw)
	if err != nil || tomlFile != "codex.toml" || !strings.Contains(string(codex), "developer_instructions") {
		t.Fatalf("codex = (%q, %v)\n%s", tomlFile, err, string(codex))
	}

	ocFile, oc, err := ProjectSubagent("opencode", "codex", raw)
	if err != nil || ocFile != "codex.md" || !strings.Contains(string(oc), "mode: subagent") {
		t.Fatalf("opencode = (%q, %v)\n%s", ocFile, err, string(oc))
	}

	cpFile, cp, err := ProjectSubagent("copilot", "codex", raw)
	if err != nil || cpFile != "codex.md" || !strings.Contains(string(cp), "execute") || strings.Contains(string(cp), "Bash") {
		t.Fatalf("copilot = (%q, %v)\n%s", cpFile, err, string(cp))
	}

	exploreRaw := []byte("---\nname: Explore\ndescription: Scout\ndisallowedTools: [Write, Edit, Agent]\n---\n\n# Explore\n")
	if _, agyExplore, err := ProjectSubagent("antigravity", "Explore", exploreRaw); err != nil ||
		strings.Contains(string(agyExplore), "edit_file") || strings.Contains(string(agyExplore), "write_file") ||
		!strings.Contains(string(agyExplore), "run_command") || !strings.Contains(string(agyExplore), "manage_task") ||
		!strings.Contains(string(agyExplore), "search_web") {
		t.Fatalf("antigravity Explore tools = %v\n%s", err, string(agyExplore))
	}
	planRaw := []byte("---\nname: Plan\ndescription: Architect\ndisallowedTools: [Agent]\n---\n\n# Plan\n")
	if _, agyPlan, err := ProjectSubagent("antigravity", "Plan", planRaw); err != nil ||
		!strings.Contains(string(agyPlan), "run_command") || !strings.Contains(string(agyPlan), "manage_task") {
		t.Fatalf("antigravity Plan tools = %v\n%s", err, string(agyPlan))
	}
	if _, ocClaude, err := ProjectSubagent("opencode", "claude", planRaw); err != nil || !strings.Contains(string(ocClaude), "action: task") {
		t.Fatalf("opencode disallowedTools = %v\n%s", err, string(ocClaude))
	}
}
