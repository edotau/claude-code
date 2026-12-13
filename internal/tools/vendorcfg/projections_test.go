package vendorcfg

import (
	"strings"
	"testing"
)

func TestProjectInstructionAndRule(t *testing.T) {
	in := []byte("# CLAUDE.md\n\nFollow rules.\n")
	out := ProjectInstruction("codex", in)
	if !HasSyncProvenance(out) || !strings.Contains(string(out), "# CLAUDE.md") {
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

func TestProjectInstructionHostBlocks(t *testing.T) {
	in := []byte("# CLAUDE.md\n\nShared.\n\n<!-- host:claude -->\n## Roster\n\nUse subagent_type.\n<!-- /host -->\n\n" +
		"<!-- host:codex -->\nCodex only.\n<!-- /host -->\nTail.\n")
	codex := string(ProjectInstruction("codex", in))
	if strings.Contains(codex, "subagent_type") || !strings.Contains(codex, "Codex only.") ||
		strings.Contains(codex, "<!-- host") || strings.Contains(codex, "<!-- /host") || !strings.Contains(codex, "Tail.") {
		t.Fatalf("codex projection kept another host's block or dropped its own:\n%s", codex)
	}
	gemini := string(ProjectInstruction("gemini", in))
	if strings.Contains(gemini, "Codex only.") || strings.Contains(gemini, "subagent_type") ||
		!strings.Contains(gemini, "Peer messages") || !strings.HasPrefix(gemini, SyncProvenancePrefix+" (gemini)") {
		t.Fatalf("gemini projection = \n%s", gemini)
	}
	if strings.Contains(string(ProjectInstruction("opencode", in)), "Peer messages") {
		t.Fatal("gemini preamble leaked into another vendor's instruction file")
	}
}

func TestProjectSubagentRelay(t *testing.T) {
	raw := []byte("---\nname: claude\ndescription: In-context worker on the host provider\ndisallowedTools: [Agent]\n" +
		"relay:\n  host: claude\n  description: Relay to Claude\n---\n\n# claude\n\n**You are terminal.** Do the work.\n")
	_, agy, err := ProjectSubagent("antigravity", "claude", raw)
	text := string(agy)
	if err != nil || strings.Contains(text, "You are terminal") || !strings.Contains(text, "dispatch --background --agent claude") ||
		!strings.Contains(text, "Relay to Claude") || strings.Contains(text, "edit_file") || !strings.Contains(text, "run_command") {
		t.Fatalf("antigravity relay = %v\n%s", err, text)
	}
	_, codex, err := ProjectSubagent("codex", "claude", raw)
	if err != nil || strings.Contains(string(codex), "You are terminal") || !strings.Contains(string(codex), "--agent claude") {
		t.Fatalf("codex relay = %v\n%s", err, string(codex))
	}
	// A body scoped to gemini stays whole on Antigravity, which is the gemini host.
	own := []byte("---\nname: scout\ndescription: Scout\nrelay:\n  host: gemini\n---\n\n# scout\n\nRead widely.\n")
	if _, agyOwn, err := ProjectSubagent("antigravity", "scout", own); err != nil || !strings.Contains(string(agyOwn), "Read widely.") {
		t.Fatalf("own-host body was replaced = %v\n%s", err, string(agyOwn))
	}
	if _, def, err := ProjectSubagent("copilot", "scout", own); err != nil ||
		!strings.Contains(string(def), "Thin forwarding wrapper to gemini") || strings.Contains(string(def), "Read widely.") {
		t.Fatalf("default relay description = %v\n%s", err, string(def))
	}
}
