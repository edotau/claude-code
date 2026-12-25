package install

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

type setupTarget struct {
	name, binary, dir, instructions, mcp string
}

func setupTargets(root, home string) []setupTarget {
	return []setupTarget{
		{"claude", "claude", root, "CLAUDE.md", filepath.Join(home, ".claude.json")},
		{"codex", "codex", paths.CodexHome(), "AGENTS.md", filepath.Join(paths.CodexHome(), "config.toml")},
		{"copilot", "copilot", paths.CopilotHome(), "copilot-instructions.md", filepath.Join(paths.CopilotHome(), "mcp-config.json")},
		{"gemini", "agy", paths.AntigravityConfigDir(), "GEMINI.md", filepath.Join(paths.AntigravityConfigDir(), "mcp_config.json")},
		{"opencode", "opencode", paths.OpencodeConfigDir(), "AGENTS.md", opencodeConfigFile()},
		{"pi runner", "pi", paths.PiDir(), "AGENTS.md", filepath.Join(paths.PiDir(), "mcp.json")},
		{"qwen launch-only", "qwen", filepath.Join(home, ".qwen"), "QWEN.md", filepath.Join(home, ".qwen", "settings.json")},
	}
}

// InspectAgentSetup checks local reachability beyond projection drift without starting agents or changing files.
func InspectAgentSetup(root, binDir string) []Step {
	home, err := os.UserHomeDir()
	if err != nil {
		return []Step{{Name: "setup-home", Status: Failed, Reason: err.Error()}}
	}
	cc := filepath.Join(binDir, "claude-code")
	out := []Step{inspectSetupFile("harness-binary", cc, true),
		inspectSetupPATH("claude-code", cc),
		inspectSetupFile("hook-binary", filepath.Join(binDir, ".hookd"), true),
		inspectSetupFile("claude-settings", filepath.Join(root, "settings.json"), false)}
	out = append(out, inspectSkillLinks(root)...)
	for _, target := range setupTargets(root, home) {
		out = append(out, inspectSetupTarget(target, root, home, binDir, cc)...)
	}
	return append(out, inspectHostDirectory(filepath.Join(binDir, "host"), cc)...)
}

func inspectSkillLinks(root string) []Step {
	links, err := SkillLinks(root)
	if err != nil {
		return []Step{{Name: "shared skills", Path: filepath.Join(root, "skills"), Status: Failed, Reason: err.Error()}}
	}
	steps := PlanLinks(root, links, false)
	for i := range steps {
		step := &steps[i]
		step.Name = "skill " + filepath.Base(step.Target)
		if sameSetupFile(step.Path, step.Target) {
			check := inspectSetupFile(step.Name, filepath.Join(step.Path, "SKILL.md"), false)
			step.Status, step.Reason = check.Status, check.Reason
		}
	}
	return steps
}

func inspectSetupTarget(t setupTarget, root, home, binDir, cc string) []Step {
	native := findNativeBinaryForHome(t.binary, home, binDir)
	shim := filepath.Join(binDir, t.binary)
	_, shimErr := os.Lstat(shim)
	_, dirErr := os.Lstat(t.dir)
	if native == "" && os.IsNotExist(shimErr) && os.IsNotExist(dirErr) {
		return []Step{{Name: t.name, Status: Skipped, Reason: "not installed or configured"}}
	}
	out := []Step{inspectSetupFile(t.name+" native", native, true)}
	if !filepath.IsAbs(t.dir) || !fsx.DirExists(t.dir) {
		out = append(out, Step{Name: t.name + " config", Path: t.dir, Status: Failed,
			Reason: "config directory is missing, disconnected or relative; projection cannot cover it"})
	} else {
		out = append(out, inspectSetupFile(t.name+" instructions", filepath.Join(t.dir, t.instructions), false),
			inspectSetupFile(t.name+" MCP config", t.mcp, false), inspectCoreRules(t, root))
	}
	if t.binary == "codex" {
		out = append(out, inspectCodexMCP(t.mcp))
	}
	if t.binary == "pi" {
		out = append(out, inspectSetupFile("pi runner extension",
			filepath.Join(t.dir, "extensions", "claude-code-harness", "index.ts"), false))
	}
	if t.binary == "qwen" {
		return append(out, Step{Name: t.name, Status: Skipped,
			Reason: "Magnitude host launch only; bare qwen and native hooks are outside the setup contract"})
	}
	out = append(out, inspectSetupShim(t.name+" shim", shim, cc), inspectSetupPATH(t.binary, shim))
	return out
}

// inspectCoreRules checks that every manifest core rule is in what the agent loads in each session.
func inspectCoreRules(t setupTarget, root string) Step {
	s := Step{Name: t.name + " core rules", Path: t.dir, Status: Unchanged}
	files, err := coreRuleFiles(root)
	if err != nil {
		s.Status, s.Reason = Failed, err.Error()
		return s
	}
	var missing []string
	for _, f := range files {
		if !loadsCoreRule(t, f) {
			missing = append(missing, filepath.Base(f))
		}
	}
	if len(missing) > 0 {
		s.Status, s.Reason = Failed, "not loaded in every session: "+strings.Join(missing, ", ")
	}
	return s
}

// loadsCoreRule looks for one core rule file in the channel the agent reads at session start.
func loadsCoreRule(t setupTarget, file string) bool {
	raw, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	front, body, _ := textx.SplitFrontmatter(string(raw))
	stem := strings.TrimSuffix(filepath.Base(file), ".md")
	has := func(path, want string) bool {
		have, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(have), want)
	}
	switch t.binary {
	case "claude":
		return !strings.Contains(front, "paths:")
	case "copilot":
		return has(filepath.Join(t.dir, "instructions", stem+".instructions.md"), `applyTo: '**'`)
	case "agy":
		return has(filepath.Join(t.dir, "rules", stem+".md"), "trigger: always_on")
	case "opencode":
		return has(t.mcp, "rules/"+stem+".md\"")
	}
	return has(filepath.Join(t.dir, t.instructions), strings.Trim(body, "\r\n"))
}

func inspectCodexMCP(path string) Step {
	s := Step{Name: "codex MCP enabled", Path: path, Status: Unchanged}
	raw, err := os.ReadFile(path)
	if err != nil {
		s.Status, s.Reason = Failed, "MCP config cannot be read"
		return s
	}
	cfg, _, err := vendorcfg.NewCodex().Decode(raw)
	if err != nil {
		s.Status, s.Reason = Failed, "MCP config cannot be decoded"
		return s
	}
	for _, server := range cfg.MCPServers {
		if server.Name == "harness" && !server.Disabled {
			return s
		}
	}
	s.Status, s.Reason = Failed, "harness MCP server is missing or explicitly disabled"
	return s
}

func inspectSetupFile(name, path string, executable bool) Step {
	s := Step{Name: name, Path: path, Status: Unchanged}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		s.Status, s.Reason = Failed, "missing or disconnected target"
	case !info.Mode().IsRegular():
		s.Status, s.Reason = Failed, "target is not a regular file"
	case executable && info.Mode().Perm()&0o111 == 0:
		s.Status, s.Reason = Failed, "target is not executable"
	case !executable && info.Size() == 0:
		s.Status, s.Reason = Failed, "target is empty"
	}
	return s
}

func inspectSetupPATH(name, canonical string) Step {
	s := Step{Name: name + " PATH", Path: canonical, Status: Unchanged}
	resolved, err := exec.LookPath(name)
	if err != nil {
		s.Status, s.Reason = Failed, "canonical launcher is not reachable on this process's PATH"
	} else if !sameSetupFile(resolved, canonical) {
		s.Status, s.Reason = Failed, "PATH bypasses canonical launcher: "+resolved
	}
	return s
}

func sameSetupFile(a, b string) bool {
	ai, ae := os.Stat(a)
	bi, be := os.Stat(b)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}

func inspectSetupShim(name, path, cc string) Step {
	s := inspectSetupFile(name, path, true)
	if s.Status != Unchanged {
		return s
	}
	raw, foreign, err := readShim(path)
	if err != nil || foreign {
		s.Status, s.Reason = Failed, "entry point is not a managed launcher script"
		return s
	}
	if target := shimAssignment(raw, "cc"); target == "" || !sameSetupFile(target, cc) {
		s.Status, s.Reason = Failed, "entry point does not reach the canonical harness binary"
		return s
	}
	if native := shimAssignment(raw, "native"); native != "" {
		check := inspectSetupFile(name, native, true)
		if check.Status != Unchanged || paths.IsHarnessShim(native) {
			s.Status, s.Reason = Failed, "native target is missing, non-executable or another harness shim: "+native
		}
	}
	return s
}

func shimAssignment(raw []byte, key string) string {
	for line := range strings.Lines(string(raw)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			words, err := shell.SplitWords(value)
			if err == nil && len(words) == 1 {
				return words[0]
			}
			return ""
		}
	}
	return ""
}

func inspectHostDirectory(dir, cc string) []Step {
	var out []Step
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, dir+string(filepath.Separator))
		out = append(out, inspectSetupShim("host/"+rel, path, cc))
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		out = append(out, Step{Name: "host entry points", Path: dir, Status: Failed,
			Reason: fmt.Sprintf("cannot inspect host directory: %v", err)})
	}
	return out
}
