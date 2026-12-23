package migrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// PlanVendorWrites converts a neutral Bundle into concrete FileOps for target, plus a loss.Report.
func PlanVendorWrites(env Env, target Vendor, b Bundle, opts Options) ([]FileOp, loss.Report, error) {
	var ops []FileOp
	var rep loss.Report
	reg := vendorcfg.DefaultRegistry()
	for _, k := range effectiveKinds(opts) {
		o, r, err := planTargetKind(env, reg, target, k, b, opts)
		if err != nil {
			return nil, rep, err
		}
		ops = append(ops, o...)
		rep = rep.With(r.Items...)
	}
	if target == VendorAntigravity && len(ops) > 0 {
		ops = append([]FileOp{antigravityManifestOp(env, b.Sources, opts)}, ops...)
	}
	return ops, rep, nil
}

func effectiveKinds(opts Options) []Kind {
	if len(opts.Kinds) > 0 {
		return opts.Kinds
	}
	return DefaultKinds()
}

func planTargetKind(env Env, reg *vendorcfg.Registry, target Vendor, k Kind, b Bundle, opts Options) ([]FileOp, loss.Report, error) {
	switch k {
	case KindMCP:
		if len(b.MCPServers) > 0 {
			return planTargetMCP(env, reg, target, b.MCPServers, opts)
		}
	case KindSkills:
		if len(b.Skills) > 0 {
			o, l := planTargetSkills(env, target, b.Skills, opts)
			return o, loss.Report{Items: l}, nil
		}
	case KindCommands:
		if len(b.Commands) > 0 {
			o, l, err := planTargetCommands(env, target, b.Commands, opts)
			return o, loss.Report{Items: l}, err
		}
	case KindAgents:
		if len(b.Subagents) > 0 {
			o, l, err := planTargetSubagents(env, target, b.Subagents, opts)
			return o, loss.Report{Items: l}, err
		}
	case KindRules:
		if len(b.Rules) > 0 {
			o, l := planTargetRules(env, target, b.Rules, opts)
			return o, loss.Report{Items: l}, nil
		}
	case KindConfig:
		if b.Config != nil {
			return planTargetConfig(env, reg, target, *b.Config)
		}
	}
	return nil, loss.Report{}, nil
}

func planTargetMCP(env Env, reg *vendorcfg.Registry, target Vendor, items []MCPItem, opts Options) ([]FileOp, loss.Report, error) {
	if target == VendorPi {
		return nil, loss.Report{Items: []loss.Loss{{
			Vendor: string(target), Path: "mcp_servers", Kind: loss.Dropped, Detail: "pi runs with --no-mcp",
		}}}, nil
	}
	codec, ok := reg.Lookup(string(target))
	if !ok {
		return nil, loss.Report{}, fmt.Errorf("migrate: no vendorcfg codec for %q", target)
	}
	scope := opts.effectiveScope()
	if scope == ScopeBoth {
		scope = ScopeUser
	}
	dstPath := env.mcpPath(target, scope, opts.effectivePluginName())
	if dstPath == "" {
		return nil, loss.Report{Items: []loss.Loss{{
			Vendor: string(target), Path: "mcp_servers", Kind: loss.Unsupported, Detail: "no MCP path for target scope",
		}}}, nil
	}
	existing, readErr := os.ReadFile(dstPath)
	existed := readErr == nil
	var curCfg vendorcfg.Config
	if existed && len(existing) > 0 {
		var err error
		if curCfg, _, err = codec.Decode(existing); err != nil {
			return nil, loss.Report{}, err
		}
	}
	mergedServers, extraLoss := mergeMCPServers(curCfg.MCPServers, items, target, opts)
	curCfg.MCPServers = mergedServers
	encoded, rep, err := codec.Encode(curCfg, existing)
	if err != nil {
		return nil, rep, err
	}
	rep = mcpLosses(rep).With(extraLoss...)
	if existed && bytes.Equal(encoded, existing) {
		return nil, rep, nil
	}
	return []FileOp{{
		Vendor:  target,
		Kind:    KindMCP,
		Action:  OpWrite,
		Path:    dstPath,
		Content: encoded,
		Bytes:   len(encoded),
		Existed: existed,
		Summary: fmt.Sprintf("%d MCP server(s)", len(mergedServers)),
	}}, rep, nil
}

func mergeMCPServers(existing []vendorcfg.MCPServer, incoming []MCPItem, target Vendor, opts Options) ([]vendorcfg.MCPServer, []loss.Loss) {
	byName := map[string]vendorcfg.MCPServer{}
	for _, s := range existing {
		byName[s.Name] = s
	}
	var items []loss.Loss
	policy := opts.effectiveConflict()
	for _, inc := range incoming {
		srv := inc.Server
		if opts.BridgeSSE && srv.Transport == string(capability.TransportSSE) && (target == VendorAntigravity || target == VendorCodex) {
			srv = bridgeSSEServer(srv)
			items = append(items, loss.Loss{
				Vendor: string(target),
				Path:   "mcp_servers." + srv.Name,
				Kind:   loss.Degraded,
				Detail: "wrapped legacy SSE endpoint with npx -y mcp-remote",
			})
		}
		if _, exists := byName[srv.Name]; exists {
			switch policy {
			case ConflictSkip:
				items = append(items, keptExisting(target, "mcp_servers."+srv.Name))
				continue
			case ConflictPrefix:
				srv.Name = string(inc.Source) + "-" + srv.Name
			case ConflictReplace:
			}
		}
		byName[srv.Name] = srv
	}
	out := make([]vendorcfg.MCPServer, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b vendorcfg.MCPServer) int { return strings.Compare(a.Name, b.Name) })
	return out, items
}

func bridgeSSEServer(s vendorcfg.MCPServer) vendorcfg.MCPServer {
	s.Transport = string(capability.TransportStdio)
	s.Command = "npx"
	s.Args = []string{"-y", "mcp-remote", s.URL}
	s.URL = ""
	return s
}

func planTargetSkills(env Env, target Vendor, skills []Skill, opts Options) ([]FileOp, []loss.Loss) {
	dir := env.skillsDir(target, opts.effectivePluginName())
	if dir == "" {
		return nil, []loss.Loss{{
			Vendor: string(target), Path: "skills", Kind: loss.Dropped, Detail: "target has no skills directory",
		}}
	}
	var ops []FileOp
	var items []loss.Loss
	policy := opts.effectiveConflict()
	for _, s := range skills {
		name := s.Name
		dstDir := filepath.Join(dir, name)
		if kept, ok := skillKept(env, target, name, dstDir, policy); ok {
			items = append(items, kept)
			continue
		}
		if fsx.DirExists(dstDir) && policy == ConflictPrefix {
			name = string(s.Source) + "-" + name
			s.Name = name
			dstDir = filepath.Join(dir, name)
		}
		if opts.LinkSkills && target != VendorAntigravity && s.Dir != "" {
			ops = append(ops, FileOp{
				Vendor: target, Kind: KindSkills, Action: OpSymlink,
				Path: dstDir, SourceDir: s.Dir, Existed: fsx.DirExists(dstDir),
				Summary: "symlink skill " + name,
			})
			continue
		}
		if s.Dir != "" {
			ops = append(ops, FileOp{
				Vendor: target, Kind: KindSkills, Action: OpCopyDir,
				Path: dstDir, SourceDir: s.Dir, Existed: fsx.DirExists(dstDir),
				Summary: "copy skill folder " + name,
			})
		}
		raw, lost := RenderSkillMarkdown(target, s)
		items = append(items, lost...)
		ops = append(ops, FileOp{
			Vendor: target, Kind: KindSkills, Action: OpWrite,
			Path: filepath.Join(dstDir, "SKILL.md"), Content: raw, Bytes: len(raw),
			Existed: fsx.FileExists(filepath.Join(dstDir, "SKILL.md")),
			Summary: "write normalized SKILL.md for " + name,
		})
	}
	return ops, items
}

// skillKept names why a skill is left alone: codex also reads the shared directory, or the skip policy holds.
func skillKept(env Env, target Vendor, name, dstDir string, policy ConflictPolicy) (loss.Loss, bool) {
	if target == VendorCodex && fsx.DirExists(filepath.Join(env.AgentsSkills, name)) {
		return loss.Loss{
			Vendor: string(target), Path: "skills." + name, Kind: loss.NotWritten,
			Detail: "codex already reads it from the shared ~/.agents/skills",
		}, true
	}
	if fsx.DirExists(dstDir) && policy == ConflictSkip {
		return keptExisting(target, "skills."+name), true
	}
	return loss.Loss{}, false
}

func planTargetCommands(env Env, target Vendor, cmds []Command, opts Options) ([]FileOp, []loss.Loss, error) {
	if target == VendorAntigravity || target == VendorCursor {
		return planCommandsAsSkills(env, target, cmds, opts)
	}
	dir := env.commandsDir(target, effectiveSingleScope(opts))
	if dir == "" {
		return nil, []loss.Loss{{
			Vendor: string(target), Path: "commands", Kind: loss.Dropped, Detail: "target has no commands directory for scope",
		}}, nil
	}
	var ops []FileOp
	var items []loss.Loss
	for _, c := range cmds {
		p, name, skip := resolveFileConflict(commandTargetPath(target, dir, c.Name), c.Name, c.Source, opts.effectiveConflict(), func(n string) string {
			return commandTargetPath(target, dir, n)
		})
		if skip {
			items = append(items, keptExisting(target, "commands."+c.Name))
			continue
		}
		c.Name = name
		raw, lost, err := RenderCommand(target, c)
		if err != nil {
			return nil, items, err
		}
		items = append(items, lost...)
		ops = append(ops, FileOp{
			Vendor: target, Kind: KindCommands, Action: OpWrite,
			Path: p, Content: raw, Bytes: len(raw), Existed: fsx.FileExists(p), Summary: "command " + c.Name,
		})
	}
	return ops, items, nil
}

func planCommandsAsSkills(env Env, target Vendor, cmds []Command, opts Options) ([]FileOp, []loss.Loss, error) {
	skills := make([]Skill, 0, len(cmds))
	var items []loss.Loss
	for _, c := range cmds {
		skills = append(skills, CommandToSkill(c))
		items = append(items, loss.Loss{
			Vendor: string(target), Path: "commands." + c.Name, Kind: loss.Degraded, Detail: "promoted slash command to skill",
		})
	}
	ops, skillLoss := planTargetSkills(env, target, skills, opts)
	return ops, append(items, skillLoss...), nil
}

func effectiveSingleScope(opts Options) Scope {
	if s := opts.effectiveScope(); s != ScopeBoth {
		return s
	}
	return ScopeUser
}

func resolveFileConflict(path, name string, src Vendor, policy ConflictPolicy, buildPath func(string) string) (string, string, bool) {
	if !fsx.FileExists(path) {
		return path, name, false
	}
	switch policy {
	case ConflictSkip:
		return path, name, true
	case ConflictPrefix:
		prefixed := string(src) + "-" + name
		return buildPath(prefixed), prefixed, false
	default:
		return path, name, false
	}
}

func commandTargetPath(target Vendor, dir, name string) string {
	switch target {
	case VendorGemini:
		return filepath.Join(dir, name+".toml")
	case VendorCopilot, VendorVSCode:
		return filepath.Join(dir, name+".prompt.md")
	default:
		return filepath.Join(dir, name+".md")
	}
}

func planTargetSubagents(env Env, target Vendor, agents []Subagent, opts Options) ([]FileOp, []loss.Loss, error) {
	scope := opts.effectiveScope()
	if scope == ScopeBoth {
		scope = ScopeUser
	}
	dir := env.agentsDir(target, scope, opts.effectivePluginName())
	if dir == "" {
		return nil, []loss.Loss{{
			Vendor: string(target), Path: "agents", Kind: loss.Dropped, Detail: "target has no subagent directory",
		}}, nil
	}
	var ops []FileOp
	var items []loss.Loss
	policy := opts.effectiveConflict()
	for _, a := range agents {
		name := a.Name
		if target == VendorAntigravity {
			name = SafeAntigravityAgentName(a.Source, name)
		}
		p := agentTargetPath(target, dir, name)
		if fsx.FileExists(p) {
			switch policy {
			case ConflictSkip:
				items = append(items, keptExisting(target, "agents."+name))
				continue
			case ConflictPrefix:
				name = string(a.Source) + "-" + name
				p = agentTargetPath(target, dir, name)
			case ConflictReplace:
			}
		}
		a.Name = name
		raw, lost, err := RenderSubagent(target, a)
		if err != nil {
			return nil, items, err
		}
		items = append(items, lost...)
		ops = append(ops, FileOp{
			Vendor: target, Kind: KindAgents, Action: OpWrite,
			Path: p, Content: raw, Bytes: len(raw), Existed: fsx.FileExists(p),
			Summary: "subagent " + name,
		})
	}
	return ops, items, nil
}

func agentTargetPath(target Vendor, dir, name string) string {
	switch target {
	case VendorCodex:
		return filepath.Join(dir, name+".toml")
	case VendorVSCode:
		return filepath.Join(dir, name+".agent.md")
	default:
		return filepath.Join(dir, name+".md")
	}
}

func planTargetRules(env Env, target Vendor, rules []Rule, opts Options) ([]FileOp, []loss.Loss) {
	scopedDir := env.scopedRulesDir(target, effectiveSingleScope(opts), opts.effectivePluginName())
	globalPath := env.globalRulePath(target)
	var ops []FileOp
	var items []loss.Loss
	for _, r := range rules {
		op, lost := planOneRule(target, r, scopedDir, globalPath, opts)
		items = append(items, lost...)
		if op != nil {
			ops = append(ops, *op)
		}
	}
	return mergeGlobalRules(ops, globalPath), items
}

// keptExisting reports an entry the skip policy left alone, so a plan never leaves one out silently.
func keptExisting(target Vendor, path string) loss.Loss {
	return loss.Loss{
		Vendor: string(target), Path: path, Kind: loss.NotWritten,
		Detail: "already in the target (--conflict prefix or replace writes it)",
	}
}

// mergeGlobalRules folds every rule bound for the one global instructions file into a single write, in rule order.
func mergeGlobalRules(ops []FileOp, globalPath string) []FileOp {
	if globalPath == "" {
		return ops
	}
	out := make([]FileOp, 0, len(ops))
	at := -1
	for _, op := range ops {
		if op.Path != globalPath {
			out = append(out, op)
			continue
		}
		if at < 0 {
			at = len(out)
			out = append(out, op)
			continue
		}
		merged := out[at]
		merged.Content = append(append(slices.Clone(merged.Content), '\n'), op.Content...)
		merged.Bytes, merged.Summary = len(merged.Content), "global instructions, always-on rules merged"
		out[at] = merged
	}
	return out
}

func planOneRule(target Vendor, r Rule, scopedDir, globalPath string, opts Options) (*FileOp, []loss.Loss) {
	if scopedDir != "" {
		p, name, skip := resolveFileConflict(ruleTargetPath(target, scopedDir, r.Name), r.Name, r.Source, opts.effectiveConflict(), func(n string) string {
			return ruleTargetPath(target, scopedDir, n)
		})
		if skip {
			return nil, []loss.Loss{keptExisting(target, "rules."+r.Name)}
		}
		r.Name = name
		raw, lost := RenderRule(target, r)
		if len(raw) == 0 {
			return nil, lost
		}
		return &FileOp{
			Vendor: target, Kind: KindRules, Action: OpWrite,
			Path: p, Content: raw, Bytes: len(raw), Existed: fsx.FileExists(p), Summary: "rule " + r.Name,
		}, lost
	}
	if globalPath != "" && (r.Trigger == TriggerAlwaysOn || opts.FlattenRules) {
		if fsx.FileExists(globalPath) && opts.effectiveConflict() == ConflictSkip {
			return nil, []loss.Loss{keptExisting(target, "rules."+r.Name)}
		}
		raw, lost := RenderRule(target, r)
		return &FileOp{
			Vendor: target, Kind: KindRules, Action: OpWrite,
			Path: globalPath, Content: raw, Bytes: len(raw), Existed: fsx.FileExists(globalPath),
			Summary: "global instructions from " + string(r.Source),
		}, lost
	}
	return nil, []loss.Loss{{
		Vendor: string(target), Path: "rules." + r.Name, Kind: loss.Dropped,
		Detail: "target has no scoped rules directory (--flatten-rules inlines always-on rules)",
	}}
}

func ruleTargetPath(target Vendor, dir, name string) string {
	switch target {
	case VendorCursor:
		return filepath.Join(dir, name+".mdc")
	case VendorCopilot, VendorVSCode:
		return filepath.Join(dir, name+".instructions.md")
	default:
		return filepath.Join(dir, name+".md")
	}
}

func planTargetConfig(env Env, reg *vendorcfg.Registry, target Vendor, cfg vendorcfg.Config) ([]FileOp, loss.Report, error) {
	codec, ok := reg.Lookup(string(target))
	if !ok {
		return nil, loss.Report{}, nil
	}
	dst := env.configPath(target)
	if dst == "" {
		return nil, loss.Report{}, nil
	}
	existing, err := os.ReadFile(dst)
	existed := err == nil
	out, rep, err := codec.Encode(cfg, existing)
	if err != nil {
		return nil, rep, err
	}
	return []FileOp{{
		Vendor: target, Kind: KindConfig, Action: OpWrite,
		Path: dst, Content: out, Bytes: len(out), Existed: existed,
		Summary: "config " + filepath.Base(dst),
	}}, rep, nil
}

func antigravityManifestOp(env Env, sources []Vendor, opts Options) FileOp {
	name := opts.effectivePluginName()
	p := filepath.Join(env.vendorDir(VendorAntigravity), "plugins", name, "plugin.json")
	srcNames := make([]string, 0, len(sources))
	for _, s := range uniqueVendors(sources) {
		srcNames = append(srcNames, string(s))
	}
	manifest := map[string]string{
		"name":        name,
		"displayName": "Migrated settings",
		"version":     "1.0.0",
		"description": "MCP servers, skills, agents, and instructions migrated from " + strings.Join(srcNames, ", ") + ".",
	}
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	raw = append(raw, '\n')
	return FileOp{
		Vendor: VendorAntigravity, Kind: KindConfig, Action: OpWrite,
		Path: p, Content: raw, Bytes: len(raw), Existed: fsx.FileExists(p),
		Summary: "Antigravity plugin.json",
	}
}
