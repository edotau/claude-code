package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupFixture(t *testing.T) (string, string, string, string) {
	t.Helper()
	home, root, binDir, backupDir := seedSyncTestHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	vendor := filepath.Join(home, "vendor")
	for _, dir := range []string{vendor, filepath.Join(home, ".qwen"), filepath.Join(root, "mods", "shared"),
		filepath.Join(root, "skills", "fixture")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(root, "skills", "fixture", "SKILL.md"), "# Fixture\n")
	links, err := SkillLinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range ApplyLinks(t.Context(), root, links, false) {
		if step.Status == Failed {
			t.Fatalf("skill link: %+v", step)
		}
	}
	for _, unit := range piExtUnits {
		path := filepath.Join(root, "mods", filepath.FromSlash(unit))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, path, "export {}\n")
	}
	for _, name := range []string{"claude", "codex", "copilot", "agy", "opencode", "pi", "qwen", "databricks"} {
		setupExecutable(t, filepath.Join(vendor, name), "#!/bin/sh\nexit 0\n")
	}
	for _, name := range []string{"claude-code", ".hookd"} {
		setupExecutable(t, filepath.Join(binDir, name), "#!/bin/sh\nexit 0\n")
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+vendor)
	for _, s := range SyncAgentHarnessWith(root, binDir, backupDir, "all", false) {
		if s.Status == Failed {
			t.Fatalf("sync failed: %+v", s)
		}
	}
	return home, root, binDir, vendor
}

func setupExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func setupHasProblem(t *testing.T, steps []Step, name, reason string) {
	t.Helper()
	for _, s := range steps {
		if s.Name == name && s.Status == Failed && strings.Contains(s.Reason, reason) {
			return
		}
	}
	t.Fatalf("missing problem %q containing %q: %+v", name, reason, steps)
}

func TestInspectAgentSetupPATHAndMissingConfig(t *testing.T) {
	_, root, binDir, vendor := setupFixture(t)
	for _, s := range InspectAgentSetup(root, binDir) {
		if s.Status == Failed {
			t.Fatalf("healthy setup: %+v", s)
		}
	}
	t.Setenv("PATH", vendor+string(os.PathListSeparator)+binDir)
	setupHasProblem(t, InspectAgentSetup(root, binDir), "codex PATH", "bypasses")
	setupExecutable(t, filepath.Join(vendor, "claude-code"), "#!/bin/sh\nexit 0\n")
	setupHasProblem(t, InspectAgentSetup(root, binDir), "claude-code PATH", "bypasses")
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "not-created"))
	setupHasProblem(t, InspectAgentSetup(root, binDir), "codex config", "missing")
	disconnected := filepath.Join(t.TempDir(), "disconnected")
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), disconnected); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", disconnected)
	setupHasProblem(t, InspectAgentSetup(root, binDir), "codex config", "disconnected")
	t.Setenv("CODEX_HOME", "relative-config")
	setupHasProblem(t, InspectAgentSetup(root, binDir), "codex config", "relative")
}

func TestSyncReconcilesClaudeTerminalShim(t *testing.T) {
	_, root, binDir, _ := setupFixture(t)
	path := filepath.Join(binDir, "claude")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, pass := range []struct {
		dry  bool
		want Status
	}{{true, Install}, {false, Installed}, {true, Unchanged}} {
		found := false
		for _, s := range SyncAgentHarnessWith(root, binDir, "", "all", pass.dry) {
			if s.Name == "claude-shim" {
				found = true
				if s.Status != pass.want {
					t.Fatalf("claude shim = %+v, want %s", s, pass.want)
				}
			}
		}
		if !found {
			t.Fatal("claude terminal shim is absent from the shared sync plan")
		}
	}
}

func TestInspectAgentSetupDisabledCodexMCP(t *testing.T) {
	home, root, binDir, _ := setupFixture(t)
	path := filepath.Join(home, ".codex", "config.toml")
	mustWrite(t, path, "[mcp_servers.harness]\ncommand = \"harness\"\nenabled = false\n")
	setupHasProblem(t, InspectAgentSetup(root, binDir), "codex MCP enabled", "explicitly disabled")
}

func TestInspectAgentSetupDisconnectedAndForeignTargets(t *testing.T) {
	_, root, binDir, vendor := setupFixture(t)
	cc := filepath.Join(binDir, "claude-code")
	shim := filepath.Join(binDir, "host", "codex")
	if err := os.Remove(filepath.Join(vendor, "codex")); err != nil {
		t.Fatal(err)
	}
	setupHasProblem(t, InspectAgentSetup(root, binDir), "host/codex", "native target")
	setupExecutable(t, shim, string(renderHostShim("/missing/harness", "codex", filepath.Join(vendor, "codex"))))
	setupHasProblem(t, InspectAgentSetup(root, binDir), "host/codex", "canonical harness")
	setupExecutable(t, shim, "#!/bin/sh\nexit 0\n")
	setupHasProblem(t, InspectAgentSetup(root, binDir), "host/codex", "not a managed")
	if err := os.Chmod(cc, 0o644); err != nil {
		t.Fatal(err)
	}
	setupHasProblem(t, InspectAgentSetup(root, binDir), "harness-binary", "not executable")
	if err := os.Remove(cc); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(vendor, "gone"), cc); err != nil {
		t.Fatal(err)
	}
	setupHasProblem(t, InspectAgentSetup(root, binDir), "harness-binary", "disconnected")
}

func TestSetupProjectionDetectsMCPDisconnectionWithoutWriting(t *testing.T) {
	home, root, binDir, _ := setupFixture(t)
	path := filepath.Join(home, ".codex", "config.toml")
	broken := "[mcp_servers.harness]\ncommand = \"/missing/harness\"\nargs = []\n"
	mustWrite(t, path, broken)
	steps := SyncAgentHarnessWith(root, binDir, "", "codex", true)
	found := false
	for _, s := range steps {
		found = found || s.Name == "codex-mcp" && s.Status == Replace
	}
	if !found {
		t.Fatalf("disconnected MCP not detected: %+v", steps)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != broken {
		t.Fatalf("dry run changed config: %q, %v", raw, err)
	}
}

func TestSyncRepairsNonExecutableShims(t *testing.T) {
	home, _, binDir, vendor := setupFixture(t)
	cc := filepath.Join(binDir, "claude-code")
	cases := []struct {
		name string
		path string
		sync func(bool) *Step
	}{
		{"launcher", filepath.Join(binDir, "codex"), func(dry bool) *Step {
			return syncLauncherShim(Options{}, "codex", "codex", home, binDir, cc, dry)
		}},
		{"host", filepath.Join(binDir, "host", "codex"), func(dry bool) *Step {
			s := syncHostShim(Options{}, Step{Path: filepath.Join(binDir, "host", "codex")},
				renderHostShim(cc, "codex", filepath.Join(vendor, "codex")), dry)
			return &s
		}},
		{"provider", filepath.Join(binDir, providerShimFile), func(dry bool) *Step {
			return syncProviderShim(Options{}, binDir, cc, dry)
		}},
		{"desktop", filepath.Join(binDir, "desktop"), func(dry bool) *Step {
			return SyncDesktopShim(Options{}, binDir, cc, dry)
		}},
		{"databricks", filepath.Join(binDir, "databricks"), func(dry bool) *Step {
			return syncDatabricksShim(Options{}, home, binDir, cc, dry)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { assertExecutableRepair(t, c.path, c.sync) })
	}
}

func assertExecutableRepair(t *testing.T, path string, sync func(bool) *Step) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if s := sync(true); s == nil || s.Status != Replace {
		t.Fatalf("dry run did not detect permission drift: %+v", s)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o111 != 0 {
		t.Fatal("dry run changed execute permission")
	}
	if s := sync(false); s == nil || s.Status != Replaced {
		t.Fatalf("sync did not repair execute permission: %+v", s)
	}
	if s := sync(true); s == nil || s.Status != Unchanged {
		t.Fatalf("repaired shim not idempotent: %+v", s)
	}
}

func TestSyncGeminiUsesResolvedConfigRoot(t *testing.T) {
	home, root, binDir, backup := seedSyncTestHome(t)
	custom := filepath.Join(home, "custom-gemini")
	t.Setenv("GEMINI_CLI_HOME", custom)
	for _, sub := range []string{"config", "antigravity-cli"} {
		if err := os.MkdirAll(filepath.Join(custom, ".gemini", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range SyncAgentHarnessWith(root, binDir, backup, "gemini", false) {
		if s.Status == Failed {
			t.Fatalf("sync failed: %+v", s)
		}
	}
	for _, name := range []string{"GEMINI.md", "mcp_config.json", "skills.json", "agents/claude.md", "rules/hooks.md"} {
		if _, err := os.Stat(filepath.Join(custom, ".gemini", "config", name)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(home, ".gemini", "config", name)); !os.IsNotExist(err) {
			t.Fatalf("wrote disconnected default config %s: %v", name, err)
		}
	}
}
