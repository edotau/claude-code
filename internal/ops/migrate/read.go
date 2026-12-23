package migrate

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// ReadVendor reads all requested setting kinds from one vendor into a neutral Bundle.
func ReadVendor(env Env, v Vendor, opts Options) (Bundle, loss.Report, error) {
	b := Bundle{Sources: []Vendor{v}}
	var rep loss.Report
	reg := vendorcfg.DefaultRegistry()

	if opts.hasKind(KindMCP) {
		items, r, err := readVendorMCP(env, reg, v, opts)
		if err != nil {
			return Bundle{}, rep, err
		}
		b.MCPServers = append(b.MCPServers, items...)
		rep = rep.With(r.Items...)
	}
	if opts.hasKind(KindSkills) {
		b.Skills = append(b.Skills, readVendorSkills(env, v)...)
	}
	if opts.hasKind(KindCommands) {
		cmds, err := readVendorCommands(env, v, opts.effectiveScope())
		if err != nil {
			return Bundle{}, rep, err
		}
		b.Commands = append(b.Commands, cmds...)
	}
	if opts.hasKind(KindAgents) {
		agents, items, err := readVendorSubagents(env, v, opts.effectiveScope())
		if err != nil {
			return Bundle{}, rep, err
		}
		b.Subagents = append(b.Subagents, agents...)
		rep = rep.With(items...)
	}
	if opts.hasKind(KindRules) {
		b.Rules = append(b.Rules, readVendorRules(env, v, opts.effectiveScope())...)
	}
	if opts.hasKind(KindConfig) {
		cfg, r, err := readVendorConfig(env, reg, v)
		if err != nil {
			return Bundle{}, rep, err
		}
		b.Config = cfg
		rep = rep.With(r.Items...)
	}
	return b, rep, nil
}

func readVendorMCP(env Env, reg *vendorcfg.Registry, v Vendor, opts Options) ([]MCPItem, loss.Report, error) {
	codec, ok := reg.Lookup(string(v))
	if !ok {
		return nil, loss.Report{}, nil
	}
	var out []MCPItem
	var rep loss.Report
	for _, sc := range scopesFor(opts.effectiveScope()) {
		p := env.mcpPath(v, sc, "")
		if !fsx.FileExists(p) {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, rep, err
		}
		cfg, r, err := codec.Decode(raw)
		if err != nil {
			return nil, rep, err
		}
		rep = rep.With(mcpLosses(r).Items...)
		for _, srv := range cfg.MCPServers {
			srv.Cwd = resolveServerCwd(srv.Cwd, env, sc)
			out = append(out, MCPItem{Source: v, Scope: sc, Server: srv})
		}
	}
	return out, rep, nil
}

// mcpLosses keeps what a whole-config pass lost about MCP servers or the file's comments; other keys are not migrated.
func mcpLosses(rep loss.Report) loss.Report {
	var out loss.Report
	for _, it := range rep.Items {
		if it.Kind == loss.CommentLost || strings.HasPrefix(it.Path, "mcp_servers") {
			out.Items = append(out.Items, it)
		}
	}
	return out
}

func readVendorConfig(env Env, reg *vendorcfg.Registry, v Vendor) (*vendorcfg.Config, loss.Report, error) {
	codec, ok := reg.Lookup(string(v))
	if !ok {
		return nil, loss.Report{}, nil
	}
	p := env.configPath(v)
	if !fsx.FileExists(p) {
		return nil, loss.Report{}, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, loss.Report{}, err
	}
	cfg, rep, err := codec.Decode(raw)
	if err != nil {
		return nil, rep, err
	}
	return &cfg, rep, nil
}

func readVendorSkills(env Env, v Vendor) []Skill {
	dir := env.skillsDir(v, "")
	if !fsx.DirExists(dir) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Skill
	for _, e := range entries {
		skillDir := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
		if err != nil {
			continue
		}
		out = append(out, ParseSkillMarkdown(v, e.Name(), skillDir, raw))
	}
	return out
}

func readVendorCommands(env Env, v Vendor, scope Scope) ([]Command, error) {
	var out []Command
	for _, sc := range scopesFor(scope) {
		dir := env.commandsDir(v, sc)
		if !fsx.DirExists(dir) {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			name, ok := commandNameFor(v, dir, path)
			if !ok {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			cmd, err := ParseCommand(v, name, raw)
			if err != nil {
				return err
			}
			out = append(out, cmd)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func commandNameFor(v Vendor, root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	switch v {
	case VendorGemini:
		if !strings.HasSuffix(slash, ".toml") {
			return "", false
		}
		return strings.ReplaceAll(strings.TrimSuffix(slash, ".toml"), "/", "-"), true
	case VendorCopilot, VendorVSCode:
		if !strings.HasSuffix(slash, ".prompt.md") {
			return "", false
		}
		return strings.ReplaceAll(strings.TrimSuffix(slash, ".prompt.md"), "/", "-"), true
	default:
		if !strings.HasSuffix(slash, ".md") {
			return "", false
		}
		return strings.ReplaceAll(strings.TrimSuffix(slash, ".md"), "/", "-"), true
	}
}

func readVendorSubagents(env Env, v Vendor, scope Scope) ([]Subagent, []loss.Loss, error) {
	var out []Subagent
	var items []loss.Loss
	for _, sc := range scopesFor(scope) {
		dir := env.agentsDir(v, sc, "")
		if !fsx.DirExists(dir) {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, items, err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name, ok := agentNameFor(v, e.Name())
			if !ok {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, items, err
			}
			a, lost, err := ParseSubagent(v, name, raw)
			if err != nil {
				return nil, items, err
			}
			out = append(out, a)
			items = append(items, lost...)
		}
	}
	return out, items, nil
}

func agentNameFor(v Vendor, base string) (string, bool) {
	switch v {
	case VendorCodex:
		if before, ok := strings.CutSuffix(base, ".toml"); ok {
			return before, true
		}
	case VendorCopilot, VendorVSCode:
		if before, ok := strings.CutSuffix(base, ".agent.md"); ok {
			return before, true
		}
		if before, ok := strings.CutSuffix(base, ".md"); ok {
			return before, true
		}
	default:
		if before, ok := strings.CutSuffix(base, ".md"); ok {
			return before, true
		}
	}
	return "", false
}

func readVendorRules(env Env, v Vendor, scope Scope) []Rule {
	var out []Rule
	if scope == ScopeUser || scope == ScopeBoth {
		if p := env.globalRulePath(v); fsx.FileExists(p) {
			if raw, err := os.ReadFile(p); err == nil && !IsMigratedMirror(raw) {
				out = append(out, ParseRule(v, ScopeUser, string(v), raw))
			}
		}
	}
	for _, sc := range scopesFor(scope) {
		dir := env.scopedRulesDir(v, sc, "")
		if !fsx.DirExists(dir) {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name, ok := ruleNameFor(v, e.Name())
			if !ok {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil || IsMigratedMirror(raw) {
				continue
			}
			out = append(out, ParseRule(v, sc, name, raw))
		}
	}
	return out
}

func ruleNameFor(v Vendor, base string) (string, bool) {
	switch v {
	case VendorCursor:
		if before, ok := strings.CutSuffix(base, ".mdc"); ok {
			return before, true
		}
	case VendorCopilot, VendorVSCode:
		if before, ok := strings.CutSuffix(base, ".instructions.md"); ok {
			return before, true
		}
	default:
		if before, ok := strings.CutSuffix(base, ".md"); ok {
			return before, true
		}
	}
	return "", false
}

func scopesFor(scope Scope) []Scope {
	switch scope {
	case ScopeWorkspace:
		return []Scope{ScopeWorkspace}
	case ScopeBoth:
		return []Scope{ScopeUser, ScopeWorkspace}
	default:
		return []Scope{ScopeUser}
	}
}

func resolveServerCwd(cwd string, env Env, scope Scope) string {
	if cwd == "" {
		return ""
	}
	out := cwd
	if env.WorkspaceDir != "" {
		out = strings.ReplaceAll(out, "${workspaceFolder}", env.WorkspaceDir)
	}
	if env.HomeDir != "" {
		out = strings.ReplaceAll(out, "$HOME", env.HomeDir)
		if strings.HasPrefix(out, "~/") {
			out = filepath.Join(env.HomeDir, out[2:])
		}
	}
	if !filepath.IsAbs(out) && scope == ScopeWorkspace && env.WorkspaceDir != "" {
		out = filepath.Join(env.WorkspaceDir, out)
	}
	return filepath.Clean(out)
}

func uniqueVendors(vs []Vendor) []Vendor {
	var out []Vendor
	for _, v := range vs {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}
