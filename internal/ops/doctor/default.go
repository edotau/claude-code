package doctor

import (
	"path/filepath"
	"time"
)

// Options names everything the built-in checks read; empty fields fall back to the harness layout under ConfigDir.
type Options struct {
	ConfigDir      string
	StateDir       string
	RepoRoot       string
	VaultPath      string
	LoginStatePath string
	MemoryDBPath   string
	SkillsDir      string
	ProxyURL       string
	ProxyTimeout   time.Duration
	VaultEnv       map[string]string
	Binaries       []Binary
	Now            func() time.Time
}

// Default returns the built-in checks in a fixed order for the given roots.
func Default(o Options) []Check {
	if o.StateDir == "" {
		o.StateDir = filepath.Join(o.ConfigDir, "state")
	}
	if o.RepoRoot == "" {
		o.RepoRoot = o.ConfigDir
	}
	if o.VaultPath == "" {
		o.VaultPath = filepath.Join(o.StateDir, "vault-v1.db") // same file name as paths.VaultPath
	}
	if o.LoginStatePath == "" {
		o.LoginStatePath = filepath.Join(o.StateDir, "providers", "login-state.json")
	}
	if o.MemoryDBPath == "" {
		o.MemoryDBPath = filepath.Join(o.StateDir, "memory", "memory.db")
	}
	if o.SkillsDir == "" {
		o.SkillsDir = filepath.Join(o.ConfigDir, "skills")
	}
	if o.ProxyTimeout <= 0 {
		o.ProxyTimeout = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	reachDB := filepath.Join(o.StateDir, "providers", "reach.db")
	return []Check{
		configuredPaths(o),
		Config(o.ConfigDir),
		CABundle(o.StateDir, o.VaultEnv),
		VSCode(o.ConfigDir, o.StateDir, ""),
		Vault(o.VaultPath),
		Credentials(o.LoginStatePath, reachDB, o.Now),
		Matrix(reachDB, o.Now),
		Codegraph(o.RepoRoot, o.StateDir, o.Now),
		Memory(o.MemoryDBPath, o.Now),
		Prompts(o.SkillsDir),
		Binaries(o.Binaries),
		HostTools(),
		CodesignCert(o.Binaries),
		Mods(o.ConfigDir),
		ModsTools(o.ConfigDir),
		Proxy(o.ProxyURL, o.ProxyTimeout),
		DecisionsWithState("", o.StateDir),
	}
}
