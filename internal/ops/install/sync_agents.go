package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// agyRuleBudgetBytes caps total synced Antigravity rules under its 20k-token aggregate budget.
const agyRuleBudgetBytes = 80 * 1024

// SyncAgentHarnessWith reconciles instructions, rules, subagents, MCP configs, and launcher shims for agentFilter.
func SyncAgentHarnessWith(root, binDir, backupDir, agentFilter string, dryRun bool) []Step {
	filter := normalizeAgentFilter(agentFilter)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	bin := filepath.Join(binDir, "claude-code")
	o := Options{BackupDir: backupDir}
	var steps []Step
	steps = append(steps, syncInstructions(o, root, home, filter, dryRun)...)
	if matchAgent(filter, "gemini") {
		if s := syncAntigravitySkillsManifest(o, home, dryRun); s != nil {
			steps = append(steps, *s)
		}
		steps = append(steps, retireRedundantAntigravitySkillLinks(o, root, home, dryRun)...)
		steps = append(steps, retireDeadSkillLinks(root, home, dryRun)...)
		steps = append(steps, syncAntigravityRules(o, root, home, dryRun)...)
		steps = append(steps, syncAntigravityCommands(o, bin, dryRun)...)
	}
	steps = append(steps, syncSubagents(o, root, home, filter, dryRun)...)
	steps = append(steps, syncHarnessMCPs(o, home, bin, filter, dryRun)...)
	if matchAgent(filter, "gemini") {
		if s := syncAntigravityCLISettings(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
		if s := syncAgyHubLink(home, dryRun); s != nil {
			steps = append(steps, *s)
		}
		if s := syncLauncherShim(o, "agy", "agy", home, binDir, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "codex") {
		steps = append(steps, syncCodexPlanes(o, root, home, binDir, bin, dryRun)...)
	}
	if matchAgent(filter, "copilot") {
		steps = append(steps, syncCopilotPlanes(o, root, home, binDir, bin, dryRun)...)
	}
	if matchAgent(filter, "opencode") {
		steps = append(steps, syncOpencodePlanes(o, root, home, binDir, bin, dryRun)...)
	}
	if matchAgent(filter, "pi") {
		steps = append(steps, syncPiPlanes(o, root, bin, dryRun)...)
	}
	steps = append(steps, retireCoworkerFiles(o, home, dryRun)...)
	if filter == "all" {
		steps = append(steps, syncGlobalShims(o, home, binDir, bin, dryRun)...)
	}
	return steps
}

func normalizeAgentFilter(agent string) string {
	s := strings.ToLower(strings.TrimSpace(agent))
	if s == "" {
		return "all"
	}
	return s
}

func matchAgent(filter, target string) bool {
	return filter == "all" || filter == target
}

// instructionTargets lists each agent's global instruction file; inline marks one with no other always-on rule channel.
func instructionTargets(home string) []instructionTarget {
	return []instructionTarget{
		{agent: "gemini", dir: paths.AntigravityConfigDir(), file: "GEMINI.md"},
		{agent: "codex", dir: paths.CodexHome(), file: "AGENTS.md", inline: true},
		{agent: "opencode", dir: paths.OpencodeConfigDir(), file: "AGENTS.md"},
		{agent: "copilot", dir: paths.CopilotHome(), file: "copilot-instructions.md"},
		{agent: "pi", dir: paths.PiDir(), file: "AGENTS.md", inline: true},
		{agent: "qwen", dir: filepath.Join(home, ".qwen"), file: "QWEN.md", inline: true},
	}
}

type instructionTarget struct {
	agent, dir, file string
	inline           bool
}

// syncInstructions gives every agent CLAUDE.md; the core rules follow it inline or through the agent's rule channel.
func syncInstructions(o Options, root, home, filter string, dryRun bool) []Step {
	src, err := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if err != nil {
		return []Step{{Name: "instructions", Path: filepath.Join(root, "CLAUDE.md"), Status: Failed, Reason: err.Error()}}
	}
	core, err := readCoreRules(root)
	if err != nil {
		return []Step{{Name: "instructions", Path: filepath.Join(root, "rules"), Status: Failed, Reason: err.Error()}}
	}
	var steps []Step
	for _, t := range instructionTargets(home) {
		if !matchAgent(filter, t.agent) || !fsx.DirExists(t.dir) {
			continue
		}
		doc := vendorcfg.ProjectInstruction(src)
		if t.inline {
			doc = vendorcfg.ProjectInstruction(src, core...)
		}
		steps = append(steps, writeProjectedFile(o, t.agent+"-rules", filepath.Join(t.dir, t.file), doc, dryRun))
	}
	return steps
}

// coreRuleFiles lists the manifest's core rule files; a root without a manifest has none.
func coreRuleFiles(root string) ([]string, error) {
	manifest, err := os.ReadFile(filepath.Join(root, "rules", "manifest.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return vendorcfg.CoreRuleFiles(manifest, root), nil
}

func readCoreRules(root string) ([][]byte, error) {
	files, err := coreRuleFiles(root)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

func syncAntigravitySkillsManifest(o Options, home string, dryRun bool) *Step {
	cfgDir := paths.AntigravityConfigDir()
	if !fsx.DirExists(cfgDir) {
		return nil
	}
	path := filepath.Join(cfgDir, "skills.json")
	skillsDir := filepath.Join(home, ".agents", "skills")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "antigravity-skills", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	doc := map[string]any{}
	if readErr == nil && len(bytes.TrimSpace(have)) > 0 {
		if err := json.Unmarshal(have, &doc); err != nil {
			return &Step{Name: "antigravity-skills", Path: path, Status: Failed, Reason: err.Error()}
		}
	}
	entries, _ := doc["entries"].([]any)
	found := false
	for _, item := range entries {
		if m, ok := item.(map[string]any); ok && m["path"] == skillsDir {
			found = true
			break
		}
	}
	if !found {
		entries = append(entries, map[string]any{"path": skillsDir})
		doc["entries"] = entries
	}
	want, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return &Step{Name: "antigravity-skills", Path: path, Status: Failed, Reason: err.Error()}
	}
	want = append(want, '\n')
	return applyHarnessConfigStep(o, "antigravity-skills", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

// retiredRules names rule files that were folded into another; sync removes their per-agent copies.
var retiredRules = []string{"hooks"}

// retireHarnessFiles removes harness-written copies that no longer have a source, then any folder they leave empty.
func retireHarnessFiles(o Options, name, reason string, files []string, dryRun bool) []Step {
	var steps []Step
	for _, f := range files {
		if s := retireFile(o, name, f, reason, dryRun); s != nil {
			steps = append(steps, *s)
			if !dryRun {
				_ = os.Remove(filepath.Dir(f))
				_ = os.Remove(filepath.Dir(filepath.Dir(f)))
			}
		}
	}
	return steps
}

// retiredUnder lists each retired name's file under dir, built by layout, skipping names that are live again.
func retiredUnder(dir string, names []string, live func(string) bool, layout func(string) string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !live(n) {
			out = append(out, filepath.Join(dir, layout(n)))
		}
	}
	return out
}

// liveRule reports whether rules/<name>.md exists under root.
func liveRule(root string) func(string) bool {
	return func(n string) bool { _, err := os.Stat(filepath.Join(root, "rules", n+".md")); return err == nil }
}

type ruleManifest struct {
	Overrides map[string]struct {
		Tier  string   `json:"tier"`
		Paths []string `json:"paths"`
		Skip  bool     `json:"skip"`
	} `json:"overrides"`
}

func syncAntigravityRules(o Options, root, home string, dryRun bool) []Step {
	cfgDir := paths.AntigravityConfigDir()
	if !fsx.DirExists(cfgDir) {
		return nil
	}
	rulesDir := filepath.Join(root, "rules")
	entries, err := os.ReadDir(rulesDir)
	if err != nil {
		return nil
	}
	var manifest ruleManifest
	if raw, err := os.ReadFile(filepath.Join(rulesDir, "manifest.json")); err == nil {
		_ = json.Unmarshal(raw, &manifest)
	}
	dstDir := filepath.Join(cfgDir, "rules")
	var steps []Step
	usedBytes := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		ov := manifest.Overrides["rules/"+e.Name()]
		if ov.Skip {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), ".md")
		raw, err := os.ReadFile(filepath.Join(rulesDir, e.Name()))
		if err != nil {
			steps = append(steps, Step{Name: "antigravity-rule", Path: filepath.Join(dstDir, e.Name()), Status: Failed, Reason: err.Error()})
			continue
		}
		doc, ok, err := vendorcfg.ProjectAntigravityRule(stem, raw, ov.Paths, ov.Tier == "core")
		if err != nil || !ok || usedBytes+len(doc) > agyRuleBudgetBytes {
			continue
		}
		usedBytes += len(doc)
		steps = append(steps, writeProjectedFile(o, "antigravity-rule", filepath.Join(dstDir, e.Name()), doc, dryRun))
	}
	old := retiredUnder(dstDir, retiredRules, liveRule(root), func(n string) string { return n + ".md" })
	return append(steps, retireHarnessFiles(o, "retire-antigravity-rule", "rule folded into another", old, dryRun)...)
}

// retireDeadSkillLinks removes ~/.agents/skills links into root/skills whose skill no longer exists.
func retireDeadSkillLinks(root, home string, dryRun bool) []Step {
	dir := filepath.Join(home, ".agents", "skills")
	have, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var steps []Step
	for _, e := range have {
		path := filepath.Join(dir, e.Name())
		target, err := os.Readlink(path)
		if err != nil || !linkInside(dir, target, []string{filepath.Join(root, "skills")}) {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			continue
		}
		steps = append(steps, removeLink("retire-dead-skill-link", path, "target "+target+" is gone", dryRun))
	}
	return steps
}

// removeLink deletes a symlink without a backup: a link holds no content, and retireFile would copy its target.
func removeLink(name, path, reason string, dryRun bool) Step {
	step := Step{Name: name, Path: path, Status: Replace, Reason: reason}
	if !dryRun {
		step.Status = Replaced
		if err := os.Remove(path); err != nil {
			step.Status, step.Reason = Failed, err.Error()
		}
	}
	return step
}

func syncSubagents(o Options, root, home, filter string, dryRun bool) []Step {
	entries, err := os.ReadDir(filepath.Join(root, "agents"))
	if err != nil {
		return nil
	}
	targets := []struct {
		agent    string
		homeDir  string
		agentDir string
		selfFile string
	}{
		{"gemini", paths.AntigravityConfigDir(), filepath.Join(paths.AntigravityConfigDir(), "agents"), "gemini.md"},
		{"codex", paths.CodexHome(), filepath.Join(paths.CodexHome(), "agents"), "codex.toml"},
		{"copilot", paths.CopilotHome(), filepath.Join(paths.CopilotHome(), "agents"), "copilot.md"},
		{"opencode", paths.OpencodeConfigDir(), filepath.Join(paths.OpencodeConfigDir(), "agents"), "opencode.md"},
	}
	var steps []Step
	for _, t := range targets {
		if !matchAgent(filter, t.agent) || !fsx.DirExists(t.homeDir) {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				steps = append(steps, projectAgentFile(o, root, t.agent, t.agentDir, e.Name(), dryRun)...)
			}
		}
		if s := retireFile(o, "retire-self-agent", filepath.Join(t.agentDir, t.selfFile), "remove self-relay agent", dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "gemini") {
		steps = append(steps, retireDeadGeminiAgents(o, home, dryRun)...)
	}
	return steps
}

// projectAgentFile writes one agents/<file> in agent's own format; a self-relay or an id OpenCode keeps is not.
func projectAgentFile(o Options, root, agent, agentDir, file string, dryRun bool) []Step {
	stem := strings.TrimSuffix(file, ".md")
	if strings.EqualFold(stem, agent) {
		return nil
	}
	if agent == "opencode" && vendorcfg.OpencodeKeepsAgent(stem) {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(root, "agents", file))
	if err != nil {
		return nil
	}
	outName, doc, err := vendorcfg.ProjectSubagent(agent, stem, raw)
	if err != nil {
		return []Step{{Name: agent + "-agent", Path: filepath.Join(agentDir, outName), Status: Failed, Reason: err.Error()}}
	}
	return []Step{writeProjectedFile(o, agent+"-agent", filepath.Join(agentDir, outName), doc, dryRun)}
}

func retireDeadGeminiAgents(o Options, home string, dryRun bool) []Step {
	deadDir := filepath.Join(paths.GeminiDir(), "agents")
	entries, err := os.ReadDir(deadDir)
	if err != nil {
		return nil
	}
	var steps []Step
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		if s := retireFile(o, "retire-gemini-agent", filepath.Join(deadDir, e.Name()), "moved to ~/.gemini/config/agents", dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	return steps
}

func syncHarnessMCPs(o Options, home, bin, filter string, dryRun bool) []Step {
	var steps []Step
	if filter == "all" {
		if s := syncClaudeMCP(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "gemini") {
		if s := syncAntigravityMCP(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
		if s := syncGeminiCLIMCP(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "codex") {
		if s := syncCodexMCP(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "copilot") {
		if s := syncCopilotMCP(o, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "opencode") {
		if s := syncOpencodeMCP(o, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "pi") {
		if s := syncPiMCP(o, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if matchAgent(filter, "qwen") {
		if s := syncQwenMCP(o, home, bin, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	return steps
}

func syncJSONHarnessMCP(o Options, name, path string, srv map[string]any, mode os.FileMode, createMissing, dryRun bool) *Step {
	have, readErr := os.ReadFile(path)
	if os.IsNotExist(readErr) && !createMissing {
		return nil
	}
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: name, Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if os.IsNotExist(readErr) || len(bytes.TrimSpace(have)) == 0 {
		have = []byte("{}\n")
	}
	want, err := vendorcfg.SpliceJSON(have, []string{"mcpServers", "harness"}, srv)
	if err != nil {
		return &Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, name, path, have, want, os.IsNotExist(readErr), mode, dryRun)
}

func syncGeminiCLIMCP(o Options, home, bin string, dryRun bool) *Step {
	srv := map[string]any{"command": bin, "args": []string{"agents", "codemode", "--mcp"}}
	return syncJSONHarnessMCP(o, "gemini-cli-mcp", filepath.Join(paths.GeminiDir(), "settings.json"), srv, 0o600, false, dryRun)
}

func syncQwenMCP(o Options, home, bin string, dryRun bool) *Step {
	dir := filepath.Join(home, ".qwen")
	if !fsx.DirExists(dir) {
		return nil
	}
	srv := map[string]any{"command": bin, "args": []string{"agents", "codemode", "--mcp"}}
	return syncJSONHarnessMCP(o, "qwen-mcp", filepath.Join(dir, "settings.json"), srv, 0o600, true, dryRun)
}

func syncPiMCP(o Options, bin string, dryRun bool) *Step {
	dir := paths.PiDir()
	if !fsx.DirExists(dir) {
		return nil
	}
	srv := map[string]any{
		"command":      bin,
		"args":         []string{"agents", "codemode", "--mcp"},
		"description":  "Harness goroutines concurrency (run_goroutines, graph_slice, ctx_search, ctx_batch, verify_changes, run_script)",
		"exposure":     "deferred",
		"toolExposure": map[string]any{"run_goroutines": "direct", "graph_slice": "direct"},
	}
	return syncJSONHarnessMCP(o, "pi-mcp", filepath.Join(dir, "mcp.json"), srv, 0o600, true, dryRun)
}

func syncClaudeMCP(o Options, home, bin string, dryRun bool) *Step {
	path := filepath.Join(home, ".claude.json")
	have, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return &Step{Name: "claude-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	srv := map[string]any{"type": "stdio", "command": bin, "args": []string{"agents", "codemode", "--mcp"}}
	want, err := vendorcfg.SpliceJSON(have, []string{"mcpServers", "harness"}, srv)
	if err == nil && ownWebServer(have, bin) {
		want, err = vendorcfg.SpliceJSON(want, []string{"mcpServers", "web_search"}, vendorcfg.Remove{})
	}
	if err != nil {
		return &Step{Name: "claude-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "claude-mcp", path, have, want, false, 0o600, dryRun)
}

func syncCopilotMCP(o Options, bin string, dryRun bool) *Step {
	dir := paths.CopilotHome()
	if !fsx.DirExists(dir) {
		return nil
	}
	path := filepath.Join(dir, "mcp-config.json")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "copilot-mcp", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if os.IsNotExist(readErr) || len(bytes.TrimSpace(have)) == 0 {
		have = []byte("{}\n")
	}
	srv := map[string]any{
		"type":    "local",
		"command": bin,
		"args":    []string{"agents", "codemode", "--mcp"},
		"tools":   []string{"*"},
	}
	want, err := vendorcfg.SpliceJSON(have, []string{"mcpServers", "harness"}, srv)
	if err != nil {
		return &Step{Name: "copilot-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "copilot-mcp", path, have, want, os.IsNotExist(readErr), 0o600, dryRun)
}

// opencodeConfigFile is OpenCode's global config: opencode.jsonc, or an existing opencode.json; "" without the dir.
func opencodeConfigFile() string {
	dir := paths.OpencodeConfigDir()
	if !fsx.DirExists(dir) {
		return ""
	}
	path := filepath.Join(dir, "opencode.jsonc")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if _, jsonErr := os.Stat(filepath.Join(dir, "opencode.json")); jsonErr == nil {
			path = filepath.Join(dir, "opencode.json")
		}
	}
	return path
}

func syncOpencodeMCP(o Options, bin string, dryRun bool) *Step {
	path := opencodeConfigFile()
	if path == "" {
		return nil
	}
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "opencode-mcp", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if os.IsNotExist(readErr) || len(bytes.TrimSpace(have)) == 0 {
		have = []byte("{}\n")
	}
	srv := map[string]any{"type": "local", "command": []string{bin, "agents", "codemode", "--mcp"}}
	want, err := vendorcfg.SpliceJSON(have, []string{"mcp", "servers", "harness"}, srv)
	if err == nil && bytes.Contains(vendorcfg.StripJSONC(have), []byte(`"harness"`)) {
		var doc struct {
			MCP map[string]json.RawMessage `json:"mcp"`
		}
		if json.Unmarshal(vendorcfg.StripJSONC(have), &doc) == nil && doc.MCP["harness"] != nil {
			want, err = vendorcfg.SpliceJSON(want, []string{"mcp", "harness"}, vendorcfg.Remove{})
		}
	}
	if err != nil {
		return &Step{Name: "opencode-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "opencode-mcp", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

func syncAntigravityCLISettings(o Options, home, bin string, dryRun bool) *Step {
	dir := filepath.Join(paths.GeminiDir(), "antigravity-cli")
	if !fsx.DirExists(dir) {
		return nil
	}
	srcRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	mapped, err := vendorcfg.MapClaudeToAgySettings(srcRaw, home, bin)
	if err != nil {
		return &Step{Name: "antigravity-settings", Path: filepath.Join(dir, "settings.json"), Status: Failed, Reason: err.Error()}
	}
	if appRaw, err := os.ReadFile(filepath.Join(paths.AntigravityConfigDir(), "config.json")); err == nil {
		if app, ok := vendorcfg.ReadAgyAppSettings(appRaw); ok {
			vendorcfg.ApplyAgyAppPreset(mapped, app, false)
		}
	}
	path := filepath.Join(dir, "settings.json")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "antigravity-settings", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	want, err := vendorcfg.MergeAgySettings(have, mapped)
	if err != nil {
		return &Step{Name: "antigravity-settings", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "antigravity-settings", path, have, want, os.IsNotExist(readErr), 0o600, dryRun)
}

func syncCodexConfig(o Options, dryRun bool) *Step {
	dir := paths.CodexHome()
	if !fsx.DirExists(dir) {
		return nil
	}
	path := filepath.Join(dir, "config.toml")
	src, err := assets.LayeredSettings(paths.ConfigDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return &Step{Name: "codex-settings", Path: path, Status: Failed, Reason: err.Error()}
	}
	if !json.Valid(src) {
		return &Step{Name: "codex-settings", Path: path, Status: Failed, Reason: "invalid settings JSON"}
	}
	overlay, losses := vendorcfg.MapClaudeToCodexOverlay(src)
	if len(losses) == 1 && losses[0].Path == "settings.json" {
		return &Step{Name: "codex-settings", Path: path, Status: Failed, Reason: losses[0].Detail}
	}
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "codex-settings", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	want, err := vendorcfg.SpliceCodexBaseline(have, overlay)
	if err != nil {
		return &Step{Name: "codex-settings", Path: path, Status: Failed, Reason: err.Error()}
	}
	step := applyHarnessConfigStep(o, "codex-settings", path, have, want, os.IsNotExist(readErr), 0o600, dryRun)
	if step.Status != Failed {
		step.Reason = "Codex UI baseline: " + strings.Join(overlay.Overrides(), ", ")
		for _, item := range losses {
			step.Reason += "; loss " + item.Path + ": " + item.Detail
		}
	}
	return step
}

func syncCodexHarnessRules(o Options, dryRun bool) *Step {
	codexDir := paths.CodexHome()
	if !fsx.DirExists(codexDir) {
		return nil
	}
	srcRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	want, err := vendorcfg.RenderCodexHarnessRules(srcRaw)
	if err != nil {
		path := filepath.Join(codexDir, "rules", "claude-code-harness.rules")
		return &Step{Name: "codex-rules", Path: path, Status: Failed, Reason: err.Error()}
	}
	if len(want) == 0 {
		return nil
	}
	path := filepath.Join(codexDir, "rules", "claude-code-harness.rules")
	step := writeProjectedFile(o, "codex-rules", path, want, dryRun)
	return &step
}

func syncCopilotSafetySettings(o Options, bin string, dryRun bool) *Step {
	copilotDir := paths.CopilotHome()
	if !fsx.DirExists(copilotDir) {
		return nil
	}
	srcRaw, err := assets.LayeredSettings(paths.ConfigDir())
	if err != nil {
		return nil
	}
	path := filepath.Join(copilotDir, "settings.json")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "copilot-settings", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	want, err := vendorcfg.SpliceCopilotSafetyBaseline(have, srcRaw)
	if err == nil {
		mapped, _ := vendorcfg.MapClaudeToCopilotSettings(srcRaw, bin)
		want, err = vendorcfg.SpliceCopilotSettings(want, mapped)
	}
	if err != nil {
		return &Step{Name: "copilot-settings", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "copilot-settings", path, have, want, os.IsNotExist(readErr), 0o600, dryRun)
}

// syncCodexPlanes runs Codex's own steps: config.toml baseline, exec-policy rules, command skills, launcher shim.
func syncCodexPlanes(o Options, root, home, binDir, bin string, dryRun bool) []Step {
	var steps []Step
	for _, s := range []*Step{
		syncCodexConfig(o, dryRun),
		syncCodexHarnessRules(o, dryRun),
	} {
		if s != nil {
			steps = append(steps, *s)
		}
	}
	steps = append(steps, syncCodexCommands(o, bin, dryRun)...)
	if s := syncLauncherShim(o, "codex", "codex", home, binDir, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	return steps
}

// syncCopilotPlanes runs Copilot steps: settings baseline, scoped instructions, command skills, stale links, shim.
func syncCopilotPlanes(o Options, root, home, binDir, bin string, dryRun bool) []Step {
	var steps []Step
	if s := syncCopilotSafetySettings(o, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	steps = append(steps, syncCopilotInstructions(o, root, dryRun)...)
	steps = append(steps, retireCopilotSkillLinks(o, root, home, dryRun)...)
	steps = append(steps, syncCopilotCommands(o, bin, dryRun)...)
	if s := syncLauncherShim(o, "copilot", "copilot", home, binDir, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	return steps
}

// syncCopilotInstructions projects core and path-scoped rules as $COPILOT_HOME/instructions/<name>.instructions.md.
func syncCopilotInstructions(o Options, root string, dryRun bool) []Step {
	home := paths.CopilotHome()
	entries, err := os.ReadDir(filepath.Join(root, "rules"))
	if !fsx.DirExists(home) || err != nil {
		return nil
	}
	var manifest ruleManifest
	if raw, err := os.ReadFile(filepath.Join(root, "rules", "manifest.json")); err == nil {
		_ = json.Unmarshal(raw, &manifest)
	}
	dstDir := filepath.Join(home, "instructions")
	const suffix = ".instructions.md"
	var steps []Step
	for _, e := range entries {
		ov := manifest.Overrides["rules/"+e.Name()]
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || ov.Skip {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, "rules", e.Name()))
		if err != nil {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), ".md")
		doc, ok := vendorcfg.ProjectCopilotInstruction(stem, raw, ov.Paths, ov.Tier == "core")
		if !ok {
			continue
		}
		steps = append(steps, writeProjectedFile(o, "copilot-instruction", filepath.Join(dstDir, stem+suffix), doc, dryRun))
	}
	old := retiredUnder(dstDir, retiredRules, liveRule(root), func(n string) string { return n + suffix })
	return append(steps, retireHarnessFiles(o, "retire-copilot-instruction", "rule folded into another", old, dryRun)...)
}

// retireCopilotSkillLinks removes $COPILOT_HOME/skills links that repeat a harness skill ~/.agents/skills serves.
func retireCopilotSkillLinks(o Options, root, home string, dryRun bool) []Step {
	dir := filepath.Join(paths.CopilotHome(), "skills")
	have, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var steps []Step
	for _, e := range have {
		path := filepath.Join(dir, e.Name())
		target, err := os.Readlink(path)
		if err != nil || target != filepath.Join(root, "skills", e.Name()) {
			continue
		}
		if _, err := os.Stat(filepath.Join(home, ".agents", "skills", e.Name())); err != nil {
			continue
		}
		step := Step{Name: "retire-copilot-skill-link", Path: path, Status: Replace, Reason: "served from ~/.agents/skills"}
		if !dryRun {
			step.Status = Replaced
			if err := os.Remove(path); err != nil {
				step.Status, step.Reason = Failed, err.Error()
			}
		}
		steps = append(steps, step)
	}
	return steps
}

// retireRedundantAntigravitySkillLinks removes ~/.gemini/config/skills links into a dir skills.json already registers.
func retireRedundantAntigravitySkillLinks(o Options, root, home string, dryRun bool) []Step {
	dir := filepath.Join(paths.AntigravityConfigDir(), "skills")
	have, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	served := []string{filepath.Join(home, ".agents", "skills"), filepath.Join(root, "skills")}
	var steps []Step
	for _, e := range have {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		path := filepath.Join(dir, e.Name())
		target, err := os.Readlink(path)
		if err != nil || !linkInside(dir, target, served) {
			continue
		}
		steps = append(steps, removeLink("retire-agy-skill-link", path, "served from ~/.agents/skills", dryRun))
	}
	return steps
}

// linkInside reports whether target, resolved against dir when relative, sits strictly under one of roots.
func linkInside(dir, target string, roots []string) bool {
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	targets := realAndRaw(filepath.Clean(target))
	for _, r := range roots {
		for _, rr := range realAndRaw(filepath.Clean(r)) {
			for _, t := range targets {
				if rel, err := filepath.Rel(rr, t); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
					return true
				}
			}
		}
	}
	return false
}

// realAndRaw returns p and p with its parent symlinks resolved, so ~/.claude as a checkout link still matches.
func realAndRaw(p string) []string {
	parent, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return []string{p}
	}
	return []string{p, filepath.Join(parent, filepath.Base(p))}
}

// syncOpencodePlanes runs OpenCode's steps: instructions, formatter default, cli.json baseline, commands, shim.
func syncOpencodePlanes(o Options, root, home, binDir, bin string, dryRun bool) []Step {
	var steps []Step
	for _, s := range []*Step{
		syncOpencodeInstructions(o, root, dryRun), syncOpencodeFormatter(o, dryRun), syncOpencodeCLI(o, root, dryRun),
	} {
		if s != nil {
			steps = append(steps, *s)
		}
	}
	steps = append(steps, syncOpencodeCommands(o, bin, dryRun)...)
	if s := syncLauncherShim(o, "opencode", "opencode", home, binDir, bin, dryRun); s != nil {
		steps = append(steps, *s)
	}
	return steps
}

// syncOpencodeCommands writes harness slash commands under $OPENCODE_CONFIG_DIR/commands/<name>.md.
func syncOpencodeCommands(o Options, bin string, dryRun bool) []Step {
	cfgDir := paths.OpencodeConfigDir()
	if !fsx.DirExists(cfgDir) {
		return nil
	}
	dstDir := filepath.Join(cfgDir, "commands")
	var steps []Step
	for _, cmd := range vendorcfg.ProjectOpencodeCommands(bin) {
		steps = append(steps, writeProjectedFile(o, "opencode-command", filepath.Join(dstDir, cmd.File), cmd.Data, dryRun))
	}
	old := retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return n + ".md" })
	return append(steps, retireHarnessFiles(o, "retire-opencode-command", "command renamed or dropped", old, dryRun)...)
}

// syncAntigravityCommands writes explicit-only harness slash-command skills under ~/.gemini/config/skills/<name>/.
func syncAntigravityCommands(o Options, bin string, dryRun bool) []Step {
	cfgDir := paths.AntigravityConfigDir()
	if !fsx.DirExists(cfgDir) {
		return nil
	}
	var steps []Step
	for _, cmd := range vendorcfg.ProjectAntigravityCommandSkills(bin) {
		path := filepath.Join(cfgDir, "skills", cmd.Name, cmd.File)
		steps = append(steps, writeProjectedFile(o, "antigravity-command", path, cmd.Data, dryRun))
	}
	return steps
}

// syncCopilotCommands writes explicit-only harness slash-command skills under $COPILOT_HOME/skills/<name>/SKILL.md.
func syncCopilotCommands(o Options, bin string, dryRun bool) []Step {
	home := paths.CopilotHome()
	if !fsx.DirExists(home) {
		return nil
	}
	dstDir := filepath.Join(home, "skills")
	var steps []Step
	for _, cmd := range vendorcfg.ProjectCopilotCommandSkills(bin) {
		path := filepath.Join(dstDir, cmd.Name, cmd.File)
		steps = append(steps, writeProjectedFile(o, "copilot-command", path, cmd.Data, dryRun))
	}
	old := retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return filepath.Join(n, "SKILL.md") })
	return append(steps, retireHarnessFiles(o, "retire-copilot-command", "command renamed or dropped", old, dryRun)...)
}

// syncCodexCommands writes explicit-only harness slash-command skills under $CODEX_HOME/skills/<name>/.
func syncCodexCommands(o Options, bin string, dryRun bool) []Step {
	home := paths.CodexHome()
	if !fsx.DirExists(home) {
		return nil
	}
	dstDir := filepath.Join(home, "skills")
	var steps []Step
	for _, sk := range vendorcfg.ProjectCodexCommandSkills(bin) {
		dir := filepath.Join(dstDir, sk.Name)
		steps = append(steps, writeProjectedFile(o, "codex-command", filepath.Join(dir, "SKILL.md"), sk.SkillMD, dryRun))
		steps = append(steps, writeProjectedFile(o, "codex-command-meta", filepath.Join(dir, "agents", "openai.yaml"), sk.AgentYAML, dryRun))
	}
	meta := retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return filepath.Join(n, "agents", "openai.yaml") })
	old := append(meta, retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return filepath.Join(n, "SKILL.md") })...)
	return append(steps, retireHarnessFiles(o, "retire-codex-command", "command renamed or dropped", old, dryRun)...)
}

// syncOpencodeInstructions references the core rule files from opencode's instructions array: live paths, no copies.
func syncOpencodeInstructions(o Options, root string, dryRun bool) *Step {
	path := opencodeConfigFile()
	manifest, mErr := os.ReadFile(filepath.Join(root, "rules", "manifest.json"))
	home, hErr := os.UserHomeDir()
	if path == "" || mErr != nil || hErr != nil {
		return nil
	}
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "opencode-instructions", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if len(bytes.TrimSpace(have)) == 0 {
		have = []byte("{}\n")
	}
	var doc struct {
		Instructions []string `json:"instructions"`
	}
	_ = json.Unmarshal(vendorcfg.StripJSONC(have), &doc)
	merged := vendorcfg.MergeOpencodeInstructions(doc.Instructions, vendorcfg.CoreRuleFiles(manifest, root), root, home)
	if slices.Equal(merged, doc.Instructions) {
		return &Step{Name: "opencode-instructions", Path: path, Status: Unchanged}
	}
	want, err := vendorcfg.SpliceJSON(have, []string{"instructions"}, merged)
	if err != nil {
		return &Step{Name: "opencode-instructions", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "opencode-instructions", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

// syncOpencodeFormatter enables OpenCode's built-in formatters via {} when opencode.jsonc leaves formatter unset.
func syncOpencodeFormatter(o Options, dryRun bool) *Step {
	path := opencodeConfigFile()
	if path == "" {
		return nil
	}
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "opencode-formatter", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if len(bytes.TrimSpace(have)) == 0 {
		have = []byte("{}\n")
	}
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(vendorcfg.StripJSONC(have), &doc)
	if raw, ok := doc["formatter"]; ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			return &Step{Name: "opencode-formatter", Path: path, Status: Unchanged}
		}
	}
	want, err := vendorcfg.SpliceJSON(have, []string{"formatter"}, vendorcfg.OpencodeDefaultFormatter())
	if err != nil {
		return &Step{Name: "opencode-formatter", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "opencode-formatter", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

// syncOpencodeCLI sets the cli.json keys mapped from settings.json that the owner's cli.json does not already set.
func syncOpencodeCLI(o Options, root string, dryRun bool) *Step {
	dir := paths.OpencodeConfigDir()
	claude, err := assets.LayeredSettings(paths.ConfigDir())
	if !fsx.DirExists(dir) || err != nil {
		return nil
	}
	theme, _ := os.ReadFile(filepath.Join(root, "theme", "opencode.json"))
	path := filepath.Join(dir, "cli.json")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "opencode-cli", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	want := have
	if len(bytes.TrimSpace(want)) == 0 {
		want = []byte("{\n  \"$schema\": \"https://opencode.ai/v2/cli.json\"\n}\n")
	}
	unset := vendorcfg.OpencodeCLIUnset(vendorcfg.MapClaudeToOpencodeCLI(claude, theme), want)
	if want, err = spliceCLIKeys(want, unset); err != nil {
		return &Step{Name: "opencode-cli", Path: path, Status: Failed, Reason: err.Error()}
	}
	if bytes.Equal(want, have) || (os.IsNotExist(readErr) && !bytes.Contains(want, []byte(","))) {
		return &Step{Name: "opencode-cli", Path: path, Status: Unchanged}
	}
	return applyHarnessConfigStep(o, "opencode-cli", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

// spliceCLIKeys sets each unset key in doc: a whole key, or the members of an object one level down.
func spliceCLIKeys(doc []byte, unset map[string]any) ([]byte, error) {
	var err error
	for _, key := range slices.Sorted(maps.Keys(unset)) {
		sub, isObj := unset[key].(map[string]any)
		if !isObj || key == "theme" {
			if doc, err = vendorcfg.SpliceJSON(doc, []string{key}, unset[key]); err != nil {
				return nil, err
			}
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(sub)) {
			if doc, err = vendorcfg.SpliceJSON(doc, []string{key, name}, sub[name]); err != nil {
				return nil, err
			}
		}
	}
	return doc, nil
}

// shimHead opens every launcher shim this install writes; readShim knows one by its `exec "$cc"` line.
const shimHead = "#!/bin/sh\n# "

// syncLauncherShim writes <binDir>/<name>, a script that re-enters `claude-code <verb> --launcher`.
func syncLauncherShim(o Options, name, verb, home, binDir, bin string, dryRun bool) *Step {
	if binDir == "" {
		return nil
	}
	cleanBin := filepath.Clean(binDir)
	if cleanBin != filepath.Join(home, ".claude", "bin") {
		if _, err := os.Stat(filepath.Join(cleanBin, "claude")); err != nil {
			return nil
		}
	}
	native := findNativeBinaryForHome(name, home, cleanBin)
	if native == "" {
		return nil
	}
	step := Step{Name: name + "-shim", Path: filepath.Join(cleanBin, name), Reason: "native " + name + " -> " + native}
	want := fmt.Sprintf(shimHead+"native %[1]s is %[2]s.\n"+
		"cc=%[3]s\n"+
		"[ -x \"$cc\" ] && exec \"$cc\" %[4]s --launcher \"$@\"\n"+
		"echo \"%[1]s: $cc is missing; running native %[1]s without the harness overlay\" >&2\n"+
		"case \"$1\" in /*/%[1]s) n=$1; shift; exec \"$n\" \"$@\" ;; esac\n"+
		"exec %[5]s \"$@\"\n", name, native, shDoubleQuote(bin), verb, shDoubleQuote(native))
	prev, foreign, err := readShim(step.Path)
	switch {
	case err == nil && !foreign && executableContent(step.Path, prev, []byte(want)):
		step.Status = Unchanged
		return &step
	case foreign && cleanBin != filepath.Join(home, ".claude", "bin"):
		step.Status, step.Reason = Unchanged, "kept native "+name+" at "+step.Path
		return &step
	case foreign:
		step.Reason += "; the " + name + " found there moves to " + shimBackupDir(o)
	}
	step.Status = Replace
	if os.IsNotExist(err) {
		step.Status = Install
	}
	if dryRun {
		return &step
	}
	return writeLauncherShim(o, step, []byte(want), foreign)
}

// readShim reads a shim this install wrote; a link or a file over 4096 bytes is foreign and is not read.
func readShim(path string) (content []byte, foreign bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return nil, true, nil
	}
	content, err = os.ReadFile(path)
	return content, err == nil && !paths.IsShimScript(content), err
}

func shimBackupDir(o Options) string { return filepath.Join(filepath.Dir(o.BackupDir), "bin") }

// writeLauncherShim renames a foreign binary into the backups (never copied: these are hundreds of MB), then writes.
func writeLauncherShim(o Options, step Step, want []byte, foreign bool) *Step {
	fail := func(err error) *Step {
		step.Status, step.Reason = Failed, err.Error()
		return &step
	}
	if foreign {
		if o.BackupDir == "" {
			return fail(errors.New("no backup directory for the existing " + step.Name + "; it was left alone"))
		}
		dir := shimBackupDir(o)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(err)
		}
		kept := filepath.Join(dir, filepath.Base(step.Path)+"."+time.Now().UTC().Format("20060102T150405Z"))
		if err := os.Rename(step.Path, kept); err != nil {
			return fail(err)
		}
	}
	if err := fsx.WriteAtomic(step.Path, want, 0o755); err != nil {
		return fail(err)
	}
	done := Replaced
	if step.Status == Install {
		done = Installed
	}
	step.Status, step.Bytes = done, int64(len(want))
	return &step
}

// findNativeBinaryForHome skips skipDir and every harness shim, so a shim never names another shim as native.
func findNativeBinaryForHome(name, home, skipDir string) string {
	if name == "agy" {
		return gemini.NativeBinary(home, skipDir)
	}
	found := paths.NativeBinary(name, skipDir)
	if found == "" || filepath.Dir(found) != filepath.Clean(skipDir) {
		return found
	}
	if real, err := filepath.EvalSymlinks(found); err == nil && filepath.Dir(real) != filepath.Clean(skipDir) {
		return real
	}
	return ""
}

// writeProjectedFile writes a synced target; a differing file is backed up first, as sync owns every target path.
func writeProjectedFile(o Options, name, path string, want []byte, dryRun bool) Step {
	prev, err := os.ReadFile(path)
	created := os.IsNotExist(err)
	if err != nil && !created {
		return Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
	}
	if !created && bytes.Equal(prev, want) {
		return Step{Name: name, Path: path, Status: Unchanged}
	}
	reason := fmt.Sprintf("%d -> %d bytes", len(prev), len(want))
	if dryRun {
		st := Replace
		if created {
			st = Install
		}
		return Step{Name: name, Path: path, Status: st, Reason: reason}
	}
	if !created && o.BackupDir != "" {
		if _, err := backupFile(o, path, name+"-"+filepath.Base(path)); err != nil {
			return Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
		}
	}
	if err := fsx.WriteAtomic(path, want, 0o644); err != nil {
		return Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
	}
	done := Replaced
	if created {
		done = Installed
	}
	return Step{Name: name, Path: path, Status: done, Bytes: int64(len(want)), Reason: reason}
}

func retireFile(o Options, name, path, reason string, dryRun bool) *Step {
	if _, err := os.Lstat(path); err != nil {
		return nil
	}
	if dryRun {
		return &Step{Name: name, Path: path, Status: Replace, Reason: reason}
	}
	if o.BackupDir != "" {
		tag := name + "-" + filepath.Base(filepath.Dir(path)) + "-" + filepath.Base(path)
		if _, err := backupFile(o, path, tag); err != nil {
			return &Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
		}
	}
	if err := os.Remove(path); err != nil {
		return &Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
	}
	return &Step{Name: name, Path: path, Status: Replaced, Reason: reason}
}

// syncCodexMCPs ensures [mcp_servers.harness] is present and current in ~/.codex/config.toml.
func syncCodexMCPBlock(have []byte, bin string) ([]byte, error) {
	args := []string{"agents", "codemode", "--mcp"}
	if cfg, _, err := vendorcfg.NewCodex().Decode(have); err == nil && slices.ContainsFunc(cfg.MCPServers, func(s vendorcfg.MCPServer) bool {
		return s.Name == "web_search" && isOwnWebServer(s.Command, s.Args, bin)
	}) {
		if have, err = vendorcfg.SpliceTOML(have, []string{"mcp_servers", "web_search"}, vendorcfg.Remove{}); err != nil {
			return nil, err
		}
	}
	if bytes.Contains(have, []byte("[mcp_servers.harness]")) {
		out, err := vendorcfg.SpliceTOML(have, []string{"mcp_servers", "harness", "command"}, bin)
		if err != nil {
			return nil, err
		}
		return vendorcfg.SpliceTOML(out, []string{"mcp_servers", "harness", "args"}, args)
	}
	block := fmt.Sprintf("\n[mcp_servers.harness]\ncommand = %q\nargs = [%q, %q, %q]\n", bin, args[0], args[1], args[2])
	trimmed := bytes.TrimRight(have, "\r\n")
	if len(trimmed) == 0 {
		return []byte(strings.TrimLeft(block, "\n")), nil
	}
	return append(slices.Clone(trimmed), []byte("\n"+block)...), nil
}
