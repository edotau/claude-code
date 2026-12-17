package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// BootstrapOptions selects the local source, configuration and installed binaries without changing them.
type BootstrapOptions struct {
	Host      string
	Root      string
	ConfigDir string
	BinDir    string
}

// BootstrapMachine records resolved paths on the machine that will run the host and its MCP process.
type BootstrapMachine struct {
	OS        string            `json:"os"`
	Arch      string            `json:"arch"`
	Home      string            `json:"home"`
	Root      string            `json:"root"`
	ConfigDir string            `json:"config_dir"`
	BinDir    string            `json:"bin_dir"`
	AgentDirs map[string]string `json:"agent_dirs"`
}

// BootstrapPlan separates local observations from commands and host actions that have not been performed.
type BootstrapPlan struct {
	Schema      int                 `json:"schema"`
	ReadOnly    bool                `json:"read_only"`
	Host        HostAdapter         `json:"host"`
	Machine     BootstrapMachine    `json:"machine"`
	MCP         vendorcfg.MCPServer `json:"mcp"`
	Prereqs     []Step              `json:"prerequisites"`
	Projections []Step              `json:"local_projections"`
	Entrypoints []HostEntrypoint    `json:"provider_entrypoints"`
	Commands    []BootstrapCommand  `json:"commands"`
	Actions     []BootstrapAction   `json:"actions"`
}

// PlanBootstrap inspects local setup and emits a host handoff without installing, authenticating or starting tools.
func PlanBootstrap(o BootstrapOptions) (BootstrapPlan, error) {
	host, err := bootstrapHost(o.Host)
	if err != nil {
		return BootstrapPlan{}, err
	}
	if err := bootstrapPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		return BootstrapPlan{}, err
	}
	m, err := bootstrapMachine(o)
	if err != nil {
		return BootstrapPlan{}, err
	}
	p := BootstrapPlan{Schema: 1, ReadOnly: true, Host: host, Machine: m}
	p.MCP = vendorcfg.MCPServer{Name: "harness", Transport: "stdio", Command: filepath.Join(m.BinDir, "claude-code"),
		Args: []string{"agents", "codemode", "--mcp"}, Env: bootstrapEnvironment(m)}
	p.Prereqs = bootstrapPrerequisites(m)
	p.Projections = bootstrapProjections(m)
	p.Entrypoints = bootstrapEntrypoints(m, host)
	p.Commands = bootstrapCommands(m)
	p.Actions = bootstrapActions(m, host)
	return p, nil
}

func bootstrapPlatform(goos, arch string) error {
	if (goos == "darwin" || goos == "linux") && (arch == "amd64" || arch == "arm64") {
		return nil
	}
	return fmt.Errorf("bootstrap: unsupported platform %s/%s; use macOS or Linux amd64/arm64 (WSL runs inside Linux)", goos, arch)
}

func bootstrapMachine(o BootstrapOptions) (BootstrapMachine, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return BootstrapMachine{}, err
	}
	m := BootstrapMachine{OS: runtime.GOOS, Arch: runtime.GOARCH, Home: home, Root: o.Root,
		ConfigDir: o.ConfigDir, BinDir: o.BinDir, AgentDirs: map[string]string{
			"codex": paths.CodexHome(), "copilot": paths.CopilotHome(), "gemini": paths.AntigravityConfigDir(),
			"opencode": paths.OpencodeConfigDir(), "pi": paths.PiDir(),
		}}
	if m.ConfigDir == "" {
		m.ConfigDir = paths.ConfigDir()
	}
	if m.Root == "" {
		m.Root = m.ConfigDir
	}
	if m.BinDir == "" {
		m.BinDir = bootstrapBinDir(m)
	}
	for _, target := range []*string{&m.Home, &m.Root, &m.ConfigDir, &m.BinDir} {
		*target, err = bootstrapPath(*target)
		if err != nil {
			return BootstrapMachine{}, err
		}
	}
	for name, dir := range m.AgentDirs {
		m.AgentDirs[name], err = bootstrapPath(dir)
		if err != nil {
			return BootstrapMachine{}, fmt.Errorf("%s config: %w", name, err)
		}
	}
	return m, nil
}

func bootstrapPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("bootstrap path must be absolute: %q", path)
	}
	return filepath.Clean(path), nil
}

func bootstrapBinDir(m BootstrapMachine) string {
	for _, dir := range []string{filepath.Join(m.ConfigDir, "bin"), filepath.Join(m.Root, "bin"),
		filepath.Join(m.Home, ".local", "bin")} {
		if inspectSetupFile("binary", filepath.Join(dir, "claude-code"), true).Status == Unchanged {
			return dir
		}
	}
	return filepath.Join(m.ConfigDir, "bin")
}

func bootstrapEnvironment(m BootstrapMachine) map[string]string {
	search := []string{m.BinDir}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if durableSearchDir(m, dir) {
			search = append(search, dir)
		}
	}
	return map[string]string{"HOME": m.Home, "CLAUDE_CONFIG_DIR": m.ConfigDir,
		"PATH":       strings.Join(search, string(os.PathListSeparator)),
		"CODEX_HOME": m.AgentDirs["codex"], "COPILOT_HOME": m.AgentDirs["copilot"],
		"GEMINI_CLI_HOME":     filepath.Dir(filepath.Dir(m.AgentDirs["gemini"])),
		"OPENCODE_CONFIG_DIR": m.AgentDirs["opencode"], "PI_CODING_AGENT_DIR": m.AgentDirs["pi"]}
}

// durableSearchDir keeps session-only Claude and Codex helper directories out of a saved host PATH.
func durableSearchDir(m BootstrapMachine, dir string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == m.BinDir {
		return false
	}
	transient := []string{filepath.Join(m.ConfigDir, "rm-guard"), filepath.Join(paths.ClaudeDir(), "rm-guard"),
		filepath.Join(m.AgentDirs["codex"], "tmp"), filepath.Join(m.Home, ".codex", "tmp")}
	for _, root := range transient {
		if rel, err := filepath.Rel(root, dir); err == nil && filepath.IsLocal(rel) {
			return false
		}
	}
	return true
}

func bootstrapPrerequisites(m BootstrapMachine) []Step {
	rows := []Step{inspectSetupFile("source instructions", filepath.Join(m.Root, "CLAUDE.md"), false),
		inspectSetupFile("harness binary", filepath.Join(m.BinDir, "claude-code"), true),
		inspectSetupFile("hook binary", filepath.Join(m.BinDir, ".hookd"), true),
		inspectSetupFile("core settings", filepath.Join(m.ConfigDir, "settings.json"), false)}
	for _, name := range []string{"bash", "git", "make", "curl"} {
		path, err := exec.LookPath(name)
		step := Step{Name: name, Path: path, Status: Unchanged}
		if err != nil {
			step.Status, step.Reason = Absent, "core bootstrap prerequisite is not on this process's PATH"
		}
		rows = append(rows, step)
	}
	return rows
}

func bootstrapProjections(m BootstrapMachine) []Step {
	if m.ConfigDir != paths.ConfigDir() && !sameSetupFile(m.ConfigDir, paths.ConfigDir()) {
		return []Step{{Name: "local projections", Status: Skipped,
			Reason: "re-run with CLAUDE_CONFIG_DIR matching --config-dir to inspect the shared sync plan"}}
	}
	return append(inspectSkillLinks(m.Root), SyncAgentHarnessWith(m.Root, m.BinDir, "", "all", true)...)
}
