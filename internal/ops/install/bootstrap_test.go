package install

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func bootstrapFixture(t *testing.T) (string, BootstrapOptions) {
	t.Helper()
	home, root, bin, _ := seedSyncTestHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	t.Setenv("PATH", bin)
	for _, name := range []string{"claude-code", ".hookd"} {
		path := filepath.Join(bin, name)
		mustWrite(t, path, "#!/bin/sh\nexit 0\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home, BootstrapOptions{Root: root, ConfigDir: root, BinDir: bin}
}

func TestBootstrapMCPPathPrefersCanonicalLaunchers(t *testing.T) {
	home, options := bootstrapFixture(t)
	native := filepath.Join(home, "native", "bin")
	guard := filepath.Join(options.ConfigDir, "rm-guard", "0123456789abcdef")
	codexHelper := filepath.Join(paths.CodexHome(), "tmp", "arg0-macos", "codex-arg0-fixture")
	original := strings.Join([]string{guard, codexHelper, native, options.BinDir, "", "relative/bin", "/usr/bin", options.BinDir},
		string(os.PathListSeparator))
	t.Setenv("PATH", original)
	plan, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{options.BinDir, native, "/usr/bin"}, string(os.PathListSeparator))
	if got := plan.MCP.Env["PATH"]; got != want || os.Getenv("PATH") != original {
		t.Fatalf("child PATH=%q want %q; parent=%q", got, want, os.Getenv("PATH"))
	}
}

func TestBootstrapReadOnlyIdempotentAndSecretFree(t *testing.T) {
	home, options := bootstrapFixture(t)
	foreign := filepath.Join(home, ".t3")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(foreign, "settings.json"), `{"foreign":"retain-me","token":"secret-sentinel"}`)
	mustWrite(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"foreign":{"env":{"KEY":"secret-sentinel"}}}}`)
	t.Setenv("PRIVATE_API_KEY", "secret-sentinel")
	before := bootstrapTree(t, home)
	first, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(before, bootstrapTree(t, home)) {
		t.Fatal("planning changed its output or the filesystem")
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-sentinel") || !first.ReadOnly || first.MCP.Command != filepath.Join(options.BinDir, "claude-code") {
		t.Fatalf("unsafe or incorrect report: %s", raw)
	}
	if first.Host.RegistrationAPI != "t3_mcp_server_update" || len(first.Commands) == 0 || len(first.Actions) == 0 {
		t.Fatalf("missing handoff: %+v", first)
	}
}

func bootstrapTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if entry.Type()&os.ModeSymlink != 0 {
			value, err = os.Readlink(path)
		} else if !entry.IsDir() {
			var raw []byte
			raw, err = os.ReadFile(path)
			value += fmt.Sprintf(" %x", sha256.Sum256(raw))
		}
		out[path] = value
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBootstrapPortableOverrides(t *testing.T) {
	home, options := bootstrapFixture(t)
	custom := filepath.Join(home, "machine paths 'quoted'")
	options.Root, options.ConfigDir, options.BinDir = custom+"/source", custom+"/config", custom+"/bin"
	for key, value := range map[string]string{"CODEX_HOME": custom + "/codex", "COPILOT_HOME": custom + "/copilot",
		"GEMINI_CLI_HOME": custom + "/gemini-home", "OPENCODE_CONFIG_DIR": custom + "/opencode",
		"PI_CODING_AGENT_DIR": custom + "/pi"} {
		t.Setenv(key, value)
	}
	plan, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Machine.Home != home || plan.Machine.Root != options.Root || plan.Machine.ConfigDir != options.ConfigDir ||
		plan.MCP.Command != filepath.Join(options.BinDir, "claude-code") {
		t.Fatalf("overrides lost: %+v", plan.Machine)
	}
	for key, value := range plan.MCP.Env {
		if key == "HOME" || key == "CLAUDE_CONFIG_DIR" || key == "PATH" {
			continue
		}
		if value != os.Getenv(key) {
			t.Errorf("%s = %s, want %s", key, value, os.Getenv(key))
		}
	}
	if got, want := plan.MCP.Env["PATH"], options.BinDir+string(os.PathListSeparator)+os.Getenv("PATH"); got != want {
		t.Fatalf("custom launcher PATH=%q want %q", got, want)
	}
	if plan.Projections[0].Status != Skipped || plan.Prereqs[1].Status != Failed {
		t.Fatal("missing targets or mismatched process config reported healthy")
	}
	if _, err := os.Stat(custom); !os.IsNotExist(err) {
		t.Fatal("plan created an override directory")
	}
}

func TestBootstrapDefaultsAndGenericAdapter(t *testing.T) {
	bootstrapFixture(t)
	plan, err := PlanBootstrap(BootstrapOptions{Host: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Machine.Root != paths.ConfigDir() || plan.Machine.BinDir != filepath.Join(paths.ConfigDir(), "bin") || plan.Host.ID != "mcp" ||
		len(plan.Entrypoints) != 0 || plan.Host.RegistrationAPI != "" {
		t.Fatalf("wrong default/generic host contract: %+v", plan)
	}
	adapters := HostAdapters()
	adapters[0].Registration = "changed"
	if HostAdapters()[0].Registration == "changed" {
		t.Fatal("adapter metadata shares mutable storage")
	}
}

func TestBootstrapInvalidHostAndPaths(t *testing.T) {
	home, options := bootstrapFixture(t)
	before := bootstrapTree(t, home)
	options.Host = "future-unknown"
	if _, err := PlanBootstrap(options); err == nil || !strings.Contains(err.Error(), "unknown bootstrap host") {
		t.Fatalf("unknown host accepted: %v", err)
	}
	options.Host, options.Root = "t3", "relative/source"
	if _, err := PlanBootstrap(options); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative source accepted: %v", err)
	}
	options.Root = filepath.Join(home, ".claude")
	t.Setenv("CODEX_HOME", "relative/codex")
	if _, err := PlanBootstrap(options); err == nil || !strings.Contains(err.Error(), "codex config") {
		t.Fatalf("relative vendor override accepted: %v", err)
	}
	if !reflect.DeepEqual(before, bootstrapTree(t, home)) {
		t.Fatal("invalid inputs wrote files")
	}
}

func TestBootstrapPlatformControls(t *testing.T) {
	for _, platform := range [][2]string{{"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "arm64"}, {"linux", "amd64"}} {
		if err := bootstrapPlatform(platform[0], platform[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, platform := range [][2]string{{"windows", "amd64"}, {"freebsd", "arm64"}, {"linux", "386"}} {
		if err := bootstrapPlatform(platform[0], platform[1]); err == nil || !strings.Contains(err.Error(), "unsupported platform") {
			t.Fatalf("unsupported platform accepted: %v", platform)
		}
	}
}

func TestBootstrapForeignAndBrokenEntrypoints(t *testing.T) {
	home, options := bootstrapFixture(t)
	host := filepath.Join(options.BinDir, "host")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(host, "codex"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(host, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := bootstrapTree(t, home)
	plan, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range plan.Entrypoints {
		if entry.Status != Failed {
			t.Fatalf("foreign or missing entrypoint reported healthy: %+v", entry)
		}
	}
	if !reflect.DeepEqual(before, bootstrapTree(t, home)) {
		t.Fatal("foreign launcher changed")
	}
}

func TestBootstrapGeminiSymlinkKeepsHomeBase(t *testing.T) {
	home, options := bootstrapFixture(t)
	base, target := filepath.Join(home, "gemini home"), filepath.Join(home, "shared-config")
	for _, dir := range []string{base, target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(base, ".gemini")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_CLI_HOME", base)
	plan, err := PlanBootstrap(options)
	if err != nil {
		t.Fatal(err)
	}
	if plan.MCP.Env["GEMINI_CLI_HOME"] != base || plan.Machine.AgentDirs["gemini"] != filepath.Join(base, ".gemini", "config") {
		t.Fatal("resolved symlink changed Gemini's home base")
	}
}

func TestBootstrapIncludesSharedSkillProjectionDrift(t *testing.T) {
	home, root, bin, _ := setupFixture(t)
	link := filepath.Join(home, ".agents", "skills", "fixture")
	foreign := t.TempDir()
	mustWrite(t, filepath.Join(foreign, "SKILL.md"), "# Foreign skill\n")
	for _, tc := range []struct {
		target string
		want   Status
	}{{"", Install}, {filepath.Join(root, "skills", "fixture"), Unchanged},
		{filepath.Join(home, "absent"), Keep}, {foreign, Keep}} {
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if tc.target != "" {
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
		}
		before := bootstrapTree(t, home)
		plan, err := PlanBootstrap(BootstrapOptions{Root: root, ConfigDir: root, BinDir: bin})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, step := range plan.Projections {
			if step.Name == "skill fixture" {
				found = true
				if step.Path != link || step.Status != tc.want {
					t.Fatalf("shared skill target %q: %+v", tc.target, step)
				}
			}
		}
		if !found || !reflect.DeepEqual(before, bootstrapTree(t, home)) {
			t.Fatal("shared skill projection was omitted or changed during inspection")
		}
	}
}
