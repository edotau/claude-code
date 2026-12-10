package migrate

import (
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// Env resolves home, workspace, and per-vendor roots; tests populate custom temp dirs without touching ~/.
type Env struct {
	HomeDir      string
	WorkspaceDir string
	VendorDirs   map[Vendor]string
	AgentsSkills string
}

// DefaultEnv returns an Env pointing at the current user's vendor directories and optional workspace.
func DefaultEnv(workspace string) Env {
	home, _ := os.UserHomeDir()
	return Env{
		HomeDir:      home,
		WorkspaceDir: workspace,
		AgentsSkills: paths.AgentsSkillsDir(),
		VendorDirs: map[Vendor]string{
			VendorClaude:        paths.ClaudeDir(),
			VendorCodex:         paths.CodexHome(),
			VendorCopilot:       paths.CopilotHome(),
			VendorGemini:        paths.GeminiDir(),
			VendorAntigravity:   paths.AntigravityConfigDir(),
			VendorOpencode:      paths.OpencodeConfigDir(),
			VendorCursor:        paths.CursorDir(),
			VendorPi:            paths.PiDir(),
			VendorClaudeDesktop: defaultDesktopDir(),
			VendorVSCode:        workspace,
		},
	}
}

func defaultDesktopDir() string {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cfg, "Claude")
}

func (e Env) vendorDir(v Vendor) string {
	if e.VendorDirs != nil {
		if d := e.VendorDirs[v]; d != "" {
			return d
		}
	}
	return ""
}

func (e Env) mcpPath(v Vendor, scope Scope, pluginName string) string {
	if scope == ScopeWorkspace {
		return e.workspaceMCPPath(v)
	}
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	return e.userMCPPath(v, dir, pluginName)
}

func (e Env) workspaceMCPPath(v Vendor) string {
	if e.WorkspaceDir == "" {
		return ""
	}
	switch v {
	case VendorClaude:
		return filepath.Join(e.WorkspaceDir, ".mcp.json")
	case VendorCursor:
		return filepath.Join(e.WorkspaceDir, ".cursor", "mcp.json")
	case VendorVSCode:
		return filepath.Join(e.WorkspaceDir, ".vscode", "mcp.json")
	}
	return ""
}

func (e Env) userMCPPath(v Vendor, dir, pluginName string) string {
	switch v {
	case VendorClaude:
		if e.HomeDir != "" {
			return filepath.Join(e.HomeDir, ".claude.json")
		}
		return filepath.Join(dir, ".mcp.json")
	case VendorCodex:
		return filepath.Join(dir, "config.toml")
	case VendorCopilot:
		return filepath.Join(dir, "mcp-config.json")
	case VendorGemini:
		return filepath.Join(dir, "settings.json")
	case VendorAntigravity:
		if pluginName != "" {
			return filepath.Join(dir, "plugins", pluginName, "mcp_config.json")
		}
		return filepath.Join(dir, "mcp_config.json")
	case VendorOpencode:
		if p := filepath.Join(dir, "opencode.jsonc"); fileExists(p) {
			return p
		}
		return filepath.Join(dir, "opencode.json")
	case VendorCursor:
		return filepath.Join(dir, "mcp.json")
	case VendorClaudeDesktop:
		return filepath.Join(dir, "claude_desktop_config.json")
	case VendorVSCode:
		return e.workspaceMCPPath(v)
	}
	return ""
}

func (e Env) configPath(v Vendor) string {
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	switch v {
	case VendorClaude:
		return filepath.Join(dir, "settings.json")
	case VendorCodex:
		return filepath.Join(dir, "config.toml")
	case VendorCopilot:
		return filepath.Join(dir, "config.json")
	case VendorGemini:
		return filepath.Join(dir, "settings.json")
	case VendorOpencode:
		return e.mcpPath(v, ScopeUser, "")
	case VendorPi:
		return filepath.Join(dir, "settings.json")
	}
	return ""
}

func (e Env) skillsDir(v Vendor, pluginName string) string {
	dir := e.vendorDir(v)
	switch v {
	case VendorClaude, VendorCodex, VendorCursor:
		if dir != "" {
			return filepath.Join(dir, "skills")
		}
	case VendorAntigravity:
		if dir != "" {
			if pluginName != "" {
				return filepath.Join(dir, "plugins", pluginName, "skills")
			}
			return filepath.Join(dir, "skills")
		}
	case VendorCopilot, VendorGemini, VendorOpencode, VendorPi:
		return e.AgentsSkills
	}
	return ""
}

func (e Env) commandsDir(v Vendor, scope Scope) string {
	if scope == ScopeWorkspace {
		if e.WorkspaceDir != "" && (v == VendorCopilot || v == VendorVSCode) {
			return filepath.Join(e.WorkspaceDir, ".github", "prompts")
		}
		return ""
	}
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	switch v {
	case VendorClaude, VendorGemini, VendorOpencode:
		return filepath.Join(dir, "commands")
	case VendorCodex:
		return filepath.Join(dir, "prompts")
	}
	return ""
}

func (e Env) agentsDir(v Vendor, scope Scope, pluginName string) string {
	if scope == ScopeWorkspace {
		if e.WorkspaceDir != "" && (v == VendorCopilot || v == VendorVSCode) {
			return filepath.Join(e.WorkspaceDir, ".github", "agents")
		}
		return ""
	}
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	switch v {
	case VendorClaude, VendorCodex, VendorCopilot, VendorGemini, VendorOpencode:
		return filepath.Join(dir, "agents")
	case VendorAntigravity:
		if pluginName != "" {
			return filepath.Join(dir, "plugins", pluginName, "agents")
		}
		return filepath.Join(dir, "agents")
	}
	return ""
}

func (e Env) globalRulePath(v Vendor) string {
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	switch v {
	case VendorClaude:
		return filepath.Join(dir, "CLAUDE.md")
	case VendorCodex, VendorOpencode, VendorPi:
		return filepath.Join(dir, "AGENTS.md")
	case VendorCopilot:
		return filepath.Join(dir, "copilot-instructions.md")
	case VendorGemini:
		return filepath.Join(dir, "GEMINI.md")
	}
	return ""
}

func (e Env) scopedRulesDir(v Vendor, scope Scope, pluginName string) string {
	if scope == ScopeWorkspace {
		if e.WorkspaceDir == "" {
			return ""
		}
		switch v {
		case VendorCursor:
			return filepath.Join(e.WorkspaceDir, ".cursor", "rules")
		case VendorCopilot, VendorVSCode:
			return filepath.Join(e.WorkspaceDir, ".github", "instructions")
		}
		return ""
	}
	dir := e.vendorDir(v)
	if dir == "" {
		return ""
	}
	switch v {
	case VendorClaude:
		return filepath.Join(dir, "rules")
	case VendorAntigravity:
		if pluginName != "" {
			return filepath.Join(dir, "plugins", pluginName, "rules")
		}
		return filepath.Join(dir, "rules")
	case VendorCopilot:
		return filepath.Join(dir, "instructions") // personal *.instructions.md, read from every directory
	}
	return ""
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
