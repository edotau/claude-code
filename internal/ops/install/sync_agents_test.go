package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedSyncTestHome(t *testing.T) (home, root, binDir, backupDir string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("COPILOT_HOME", "")
	root = filepath.Join(home, ".claude")
	binDir = filepath.Join(root, "bin")
	backupDir = filepath.Join(root, "state", "backups")
	for _, dir := range []string{
		root, binDir, filepath.Join(root, "rules"), filepath.Join(root, "agents"),
		filepath.Join(home, ".gemini", "config"), filepath.Join(home, ".gemini", "agents"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".codex"), filepath.Join(home, ".copilot"),
		filepath.Join(home, ".config", "opencode"), filepath.Join(home, ".pi", "agent"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(root, "CLAUDE.md"), "# CLAUDE.md\n\nRoot rules.\n")
	mustWrite(t, filepath.Join(root, "settings.json"), `{"permissions":{"defaultMode":"auto","allow":["Edit","Bash(rtk *)"],"deny":["Bash(sudo:*)"]},"statusLine":{"command":"$HOME/.claude/bin/claude-code statusline"}}`)
	mustWrite(t, filepath.Join(home, ".copilot", "settings.json"), `{"defaultPermissionMode":"allow-all","model":"gpt-6.1-sol"}`+"\n")
	mustWrite(t, filepath.Join(root, "rules", "manifest.json"), `{"overrides":{"rules/hooks.md":{"tier":"path","paths":["cmd/hookd/**"]}}}`)
	mustWrite(t, filepath.Join(root, "rules", "hooks.md"), "# Hooks\n\nNo new restriction hooks.\n")
	mustWrite(t, filepath.Join(root, "agents", "claude.md"), "---\nname: claude\ndescription: General worker\n---\n\n# claude\n")
	mustWrite(t, filepath.Join(root, "agents", "gemini.md"), "---\nname: gemini\ndescription: Gemini relay\n---\n\n# gemini\n")
	mustWrite(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{}}`+"\n")
	mustWrite(t, filepath.Join(home, ".gemini", "agents", "stale.md"), "old\n")
	mustWrite(t, filepath.Join(home, ".codex", "AGENTS.md"), "hand authored\n")
	mustWrite(t, filepath.Join(home, ".config", "opencode", "opencode.jsonc"), "{\n  // keep comment\n  \"theme\": \"dark\"\n}\n")
	return home, root, binDir, backupDir
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSyncAgentHarnessIdempotentAndProvenance(t *testing.T) {
	home, root, binDir, backupDir := seedSyncTestHome(t)
	steps := SyncAgentHarnessWith(root, binDir, backupDir, "all", false)
	for _, s := range steps {
		if s.Status == Failed {
			t.Fatalf("step %s (%s) failed: %s", s.Name, s.Path, s.Reason)
		}
	}
	// Sync owns its target paths (owner, 2026-12-14): a differing ~/.codex/AGENTS.md is overwritten.
	codexRules, _ := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if strings.TrimSpace(string(codexRules)) == "hand authored" {
		t.Fatalf("codex AGENTS.md was not synced: %q", string(codexRules))
	}
	// Dead ~/.gemini/agents/stale.md is retired and self-relay gemini.md is omitted.
	if _, err := os.Stat(filepath.Join(home, ".gemini", "agents", "stale.md")); !os.IsNotExist(err) {
		t.Fatal("stale ~/.gemini/agents/stale.md was not retired")
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "config", "agents", "gemini.md")); !os.IsNotExist(err) {
		t.Fatal("self-relay gemini.md should not be written to ~/.gemini/config/agents")
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "config", "agents", "claude.md")); err != nil {
		t.Fatalf("missing ~/.gemini/config/agents/claude.md: %v", err)
	}
	// A second run, dry, reports every step Unchanged.
	dry := SyncAgentHarnessWith(root, binDir, backupDir, "all", true)
	for _, s := range dry {
		if s.Status != Unchanged {
			t.Fatalf("second run not idempotent: %s (%s) = %s (%s)", s.Name, s.Path, s.Status, s.Reason)
		}
	}
}

func TestSyncAgentHarnessMCPAllFiveConfigs(t *testing.T) {
	home, root, binDir, backupDir := seedSyncTestHome(t)
	SyncAgentHarnessWith(root, binDir, backupDir, "all", false)
	checks := []struct {
		path string
		want string
	}{
		{filepath.Join(home, ".claude.json"), "codemode"},
		{filepath.Join(home, ".gemini", "config", "mcp_config.json"), "codemode"},
		{filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.harness]"},
		{filepath.Join(home, ".copilot", "mcp-config.json"), `"tools"`},
		{filepath.Join(home, ".config", "opencode", "opencode.jsonc"), "// keep comment"},
		{filepath.Join(home, ".gemini", "config", "skills.json"), ".agents/skills"},
		{filepath.Join(home, ".gemini", "config", "rules", "hooks.md"), "trigger: glob"},
		{filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), "claude-code statusline"},
		{filepath.Join(home, ".codex", "rules", "claude-code-harness.rules"), `prefix_rule(pattern = ["sudo"], decision = "forbidden")`},
		{filepath.Join(home, ".copilot", "settings.json"), `"includeCoAuthoredBy": false`},
		{filepath.Join(home, ".copilot", "settings.json"), `"defaultPermissionMode":"allow-all"`},
	}
	for _, c := range checks {
		raw, err := os.ReadFile(c.path)
		if err != nil || !strings.Contains(string(raw), c.want) {
			t.Fatalf("%s missing %q (err=%v):\n%s", c.path, c.want, err, string(raw))
		}
	}
}

func TestSyncAgentHarnessRespectsCodexHome(t *testing.T) {
	home, root, binDir, backupDir := seedSyncTestHome(t)
	custom := filepath.Join(home, "custom-codex")
	t.Setenv("CODEX_HOME", custom)
	coworker := filepath.Join(custom, "agents", "coworker.toml")
	if err := os.MkdirAll(filepath.Dir(coworker), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, coworker, "name = \"coworker\"\n")
	steps := SyncAgentHarnessWith(root, binDir, backupDir, "codex", false)
	for _, s := range steps {
		if s.Status == Failed {
			t.Fatalf("step %s (%s) failed: %s", s.Name, s.Path, s.Reason)
		}
	}
	if _, err := os.Stat(coworker); !os.IsNotExist(err) {
		t.Fatalf("coworker.toml under CODEX_HOME was not retired")
	}
	if _, err := os.Stat(filepath.Join(custom, "config.toml")); err != nil {
		t.Fatalf("missing config.toml under CODEX_HOME: %v", err)
	}
}

func TestSyncAgyHubLinkDeduplicatesAndPreservesCustomSymlink(t *testing.T) {
	home := t.TempDir()
	hub := filepath.Join(home, ".gemini", "bin", "agy")
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(filepath.Dir(hub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hub, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	localAgy := filepath.Join(localBin, "agy")
	if err := os.WriteFile(localAgy, []byte("#!/bin/sh\n# duplicate copy\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	step := syncAgyHubLink(home, false)
	if step == nil || step.Status != Replaced {
		t.Fatalf("syncAgyHubLink replace = %+v, want Replaced", step)
	}
	if target, err := os.Readlink(localAgy); err != nil || target != filepath.Join("..", "..", ".gemini", "bin", "agy") {
		t.Fatalf("Readlink(%s) = (%q, %v)", localAgy, target, err)
	}
	if step2 := syncAgyHubLink(home, false); step2 == nil || step2.Status != Unchanged {
		t.Fatalf("syncAgyHubLink idempotent = %+v, want Unchanged", step2)
	}
	custom := filepath.Join(home, "custom-agy")
	if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(localAgy)
	if err := os.Symlink(custom, localAgy); err != nil {
		t.Fatal(err)
	}
	if step3 := syncAgyHubLink(home, false); step3 == nil || step3.Status != Kept {
		t.Fatalf("syncAgyHubLink custom symlink = %+v, want Kept", step3)
	}
}

// TestSyncHostShims verifies host entry point creation, idempotence, and foreign file preservation.
func TestSyncHostShims(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".claude", "bin")
	vendorDir := filepath.Join(home, "vendor")
	cc := filepath.Join(binDir, "claude-code")
	for _, dir := range []string{binDir, vendorDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range append([]string{cc}, vendorBins(vendorDir)...) {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("PATH", vendorDir)
	assertHostSteps(t, syncHostShims(Options{}, home, binDir, cc, false), Installed)
	assertHostShims(t, filepath.Join(binDir, "host"))
	assertHostSteps(t, syncHostShims(Options{}, home, binDir, cc, true), Unchanged)
	claudeHost := filepath.Join(binDir, "host", "claude")
	mustWrite(t, claudeHost, "foreign\n")
	after := syncHostShims(Options{}, home, binDir, cc, false)
	if len(after) != 4 || after[0].Status != Skipped {
		t.Fatalf("foreign host shim steps = %+v, want claude Skipped", after)
	}
	if raw, err := os.ReadFile(claudeHost); err != nil || string(raw) != "foreign\n" {
		t.Fatalf("foreign claude shim modified: %q, err=%v", string(raw), err)
	}
}

func vendorBins(dir string) []string {
	names := []string{"claude", "codex", "opencode", "pi"}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(dir, n)
	}
	return out
}

func assertHostSteps(t *testing.T, steps []Step, want Status) {
	t.Helper()
	if len(steps) != 4 {
		t.Fatalf("len(steps) = %d, want 4: %+v", len(steps), steps)
	}
	for _, s := range steps {
		if s.Status != want {
			t.Fatalf("step %s (%s) = %s (%s), want %s", s.Name, s.Path, s.Status, s.Reason, want)
		}
	}
}

func assertHostShims(t *testing.T, hostDir string) {
	t.Helper()
	checks := []struct{ name, want string }{
		{"claude", `exec "$cc" claude --launcher "$native" -- "$@"`},
		{"codex", "--version|--help|-h|app-server"},
		{"opencode", "--version|--help|-h|serve"},
		{"pi", `exec "$cc" pi --launcher "$native" "$@"`},
	}
	for _, c := range checks {
		raw, err := os.ReadFile(filepath.Join(hostDir, c.name))
		if err != nil || !strings.Contains(string(raw), c.want) {
			t.Fatalf("%s shim missing %q (err=%v):\n%s", c.name, c.want, err, string(raw))
		}
	}
}
