package paths

import (
	"os"
	"path/filepath"
)

// Vendor calculators do not create or inspect directories, including when environment overrides are relative.
func ClaudeDir() string {
	return vendorHome("CLAUDE_CONFIG_DIR", ".claude")
}

func CodexHome() string {
	return vendorHome("CODEX_HOME", ".codex")
}

func CopilotHome() string {
	return vendorHome("COPILOT_HOME", ".copilot")
}

// GEMINI_CLI_HOME replaces Gemini's home base, not its .gemini subdirectory.
func GeminiDir() string {
	if home := os.Getenv("GEMINI_CLI_HOME"); home != "" {
		return filepath.Join(home, ".gemini")
	}
	return vendorHome("", ".gemini")
}

func OpencodeConfigDir() string {
	if dir := os.Getenv("OPENCODE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "opencode")
	}
	return vendorHome("", ".config", "opencode")
}

func AntigravityConfigDir() string {
	return filepath.Join(GeminiDir(), "config")
}

func CursorDir() string {
	return vendorHome("CURSOR_CONFIG_DIR", ".cursor")
}

func PiDir() string {
	return vendorHome("PI_CODING_AGENT_DIR", ".pi", "agent")
}

func AgentsSkillsDir() string {
	return vendorHome("", ".agents", "skills")
}

func vendorHome(envName string, parts ...string) string {
	if envName != "" {
		if dir := os.Getenv(envName); dir != "" {
			return dir
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(parts...)
	}
	return filepath.Join(append([]string{home}, parts...)...)
}
