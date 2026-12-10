package migrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
)

func testEnv(t *testing.T) Env {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	ws := filepath.Join(root, "ws")
	return Env{
		HomeDir:      home,
		WorkspaceDir: ws,
		AgentsSkills: filepath.Join(home, ".agents", "skills"),
		VendorDirs: map[Vendor]string{
			VendorClaude:        filepath.Join(home, ".claude"),
			VendorCodex:         filepath.Join(home, ".codex"),
			VendorCopilot:       filepath.Join(home, ".copilot"),
			VendorGemini:        filepath.Join(home, ".gemini"),
			VendorAntigravity:   filepath.Join(home, ".gemini", "config"),
			VendorOpencode:      filepath.Join(home, ".config", "opencode"),
			VendorCursor:        filepath.Join(home, ".cursor"),
			VendorPi:            filepath.Join(home, ".pi", "agent"),
			VendorClaudeDesktop: filepath.Join(home, "Claude"),
			VendorVSCode:        ws,
		},
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedClaudeHome writes one MCP server, skill, command, agent and rules file under the Claude vendor dir.
func seedClaudeHome(t *testing.T, env Env) {
	t.Helper()
	mustWrite(t, filepath.Join(env.HomeDir, ".claude.json"), `{
  "mcpServers": {
    "github": {
      "url": "https://api.githubcopilot.com/mcp/",
      "headers": { "Authorization": "Bearer ${GITHUB_TOKEN}" }
    }
  }
}`)
	mustWrite(t, filepath.Join(env.VendorDirs[VendorClaude], "skills", "deploy", "SKILL.md"), "# Deploy\n\nDeploys the service cleanly.\n")
	mustWrite(t, filepath.Join(env.VendorDirs[VendorClaude], "commands", "review.md"), "---\ndescription: Review diff\n---\nCheck $ARGUMENTS thoroughly.\n")
	mustWrite(t, filepath.Join(env.VendorDirs[VendorClaude], "agents", "research.md"), "---\nname: research\ndescription: Code scout\ntools: [Read, Bash]\nmodel: haiku\n---\nExplore the repo.\n")
	mustWrite(t, filepath.Join(env.VendorDirs[VendorClaude], "CLAUDE.md"), "# Global Rules\n\nKeep changes small.\n")
}

// checkAntigravityPlugin asserts the applied plugin: its manifest, the prefixed agent and the promoted command.
func checkAntigravityPlugin(t *testing.T, pluginDir string) {
	t.Helper()
	// Check plugin.json parses.
	rawPlugin, err := os.ReadFile(filepath.Join(pluginDir, "plugin.json"))
	if err != nil {
		t.Fatalf("missing plugin.json: %v", err)
	}
	var pj map[string]any
	if err := json.Unmarshal(rawPlugin, &pj); err != nil || pj["name"] != "migrated-settings" {
		t.Fatalf("invalid plugin.json: %s", rawPlugin)
	}

	// Check reserved agent name "research" was prefixed to "claude-research" with mapped tools.
	rawAgent, err := os.ReadFile(filepath.Join(pluginDir, "agents", "claude-research.md"))
	if err != nil {
		t.Fatalf("expected prefixed agent claude-research.md: %v", err)
	}
	agentText := string(rawAgent)
	if !strings.Contains(agentText, "subagent: true") || !strings.Contains(agentText, "read_file") || !strings.Contains(agentText, "run_command") {
		t.Fatalf("unexpected antigravity agent:\n%s", agentText)
	}

	// Check command was promoted to skill.
	if _, err := os.Stat(filepath.Join(pluginDir, "skills", "review", "SKILL.md")); err != nil {
		t.Fatalf("expected promoted command skill review/SKILL.md: %v", err)
	}
}

func TestClaudeToAntigravityPlanApplyRollback(t *testing.T) {
	env := testEnv(t)
	seedClaudeHome(t, env)

	// Discover should find Claude items.
	inv, err := Discover(env, Options{Scope: ScopeUser})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(inv.Vendors) != 1 || inv.Vendors[0].Vendor != VendorClaude {
		t.Fatalf("unexpected inventory: %+v", inv)
	}

	// Plan Claude -> Antigravity plugin.
	plan, err := Plan(env, Options{
		From:       []Vendor{VendorClaude},
		To:         []Vendor{VendorAntigravity},
		PluginName: "migrated-settings",
		Scope:      ScopeUser,
	})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if len(plan.Ops) == 0 {
		t.Fatal("expected planned ops for antigravity")
	}

	// Apply and verify outputs.
	backupRoot := filepath.Join(t.TempDir(), "backups")
	res, err := Apply(plan, backupRoot)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	pluginDir := filepath.Join(env.VendorDirs[VendorAntigravity], "plugins", "migrated-settings")

	checkAntigravityPlugin(t, pluginDir)

	// Rollback should remove newly created plugin files.
	if err := Rollback(res.BackupDir); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	if fileExists(filepath.Join(pluginDir, "plugin.json")) {
		t.Fatal("expected plugin.json removed after rollback")
	}
}

func TestBidirectionalCodexAndGeminiConversions(t *testing.T) {
	env := testEnv(t)
	mustWrite(t, filepath.Join(env.VendorDirs[VendorCodex], "agents", "auditor.toml"), `
name = "auditor"
description = "Security auditor"
developer_instructions = "Inspect diffs for regressions."
`)
	mustWrite(t, filepath.Join(env.VendorDirs[VendorGemini], "commands", "git", "commit.toml"), `
description = "Draft commit"
prompt = "Summarize {{args}} as a commit message."
`)

	// Codex + Gemini -> Claude.
	plan, err := Plan(env, Options{
		From: []Vendor{VendorCodex, VendorGemini},
		To:   []Vendor{VendorClaude},
	})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	res, err := Apply(plan, filepath.Join(t.TempDir(), "backups"))
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if res.Applied < 2 {
		t.Fatalf("expected at least 2 applied ops, got %d", res.Applied)
	}

	cmdRaw, err := os.ReadFile(filepath.Join(env.VendorDirs[VendorClaude], "commands", "git-commit.md"))
	if err != nil {
		t.Fatalf("missing claude git-commit.md: %v", err)
	}
	if !strings.Contains(string(cmdRaw), "$ARGUMENTS") {
		t.Fatalf("expected {{args}} translated to $ARGUMENTS, got:\n%s", cmdRaw)
	}

	agRaw, err := os.ReadFile(filepath.Join(env.VendorDirs[VendorClaude], "agents", "auditor.md"))
	if err != nil {
		t.Fatalf("missing claude auditor.md: %v", err)
	}
	if !strings.Contains(string(agRaw), "Inspect diffs for regressions.") {
		t.Fatalf("unexpected claude auditor.md:\n%s", agRaw)
	}
}

func TestCursorRulesToAntigravityGlobExpansionAndCap(t *testing.T) {
	raw := []byte("---\nglobs: src/**/*.{ts,tsx}\ndescription: TS rules\n---\nUse strict types.\n")
	r := ParseRule(VendorCursor, ScopeWorkspace, "ts", raw)
	if r.Trigger != TriggerGlob {
		t.Fatalf("expected TriggerGlob, got %q", r.Trigger)
	}
	out, lost := RenderRule(VendorAntigravity, r)
	if len(lost) != 0 {
		t.Fatalf("unexpected loss: %+v", lost)
	}
	if !strings.Contains(string(out), "**/src/**/*.ts, **/src/**/*.tsx") {
		t.Fatalf("expected expanded prefixed globs, got:\n%s", out)
	}

	// Oversized rule (>24 KB) must report loss.Unsupported and not truncate.
	big := Rule{Source: VendorClaude, Name: "huge", Trigger: TriggerAlwaysOn, Body: strings.Repeat("a", 25*1024)}
	outBig, lostBig := RenderRule(VendorAntigravity, big)
	if len(outBig) != 0 || len(lostBig) != 1 || lostBig[0].Kind != loss.Unsupported {
		t.Fatalf("expected unsupported loss for >24KB rule, got len=%d loss=%+v", len(outBig), lostBig)
	}
}

func TestAntigravityPersonalConfigPaths(t *testing.T) {
	env := Env{
		HomeDir:    "/home/u",
		VendorDirs: map[Vendor]string{VendorAntigravity: "/home/u/.gemini/config"},
	}
	if got := env.skillsDir(VendorAntigravity, ""); got != "/home/u/.gemini/config/skills" {
		t.Fatalf("skillsDir = %q", got)
	}
	if got := env.agentsDir(VendorAntigravity, ScopeUser, ""); got != "/home/u/.gemini/config/agents" {
		t.Fatalf("agentsDir = %q", got)
	}
	if got := env.scopedRulesDir(VendorAntigravity, ScopeUser, ""); got != "/home/u/.gemini/config/rules" {
		t.Fatalf("scopedRulesDir = %q", got)
	}
}
