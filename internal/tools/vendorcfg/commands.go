package vendorcfg

import (
	"bytes"
	"cmp"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

// HarnessCommand defines one deterministic harness slash command projected across external agent CLIs.
type HarnessCommand struct {
	Name         string
	CopilotName  string
	DisplayName  string
	Description  string
	ArgumentHint string
	Body         string
}

// ProjectedCommand holds one rendered command or skill markdown document.
type ProjectedCommand struct {
	Name string
	File string
	Data []byte
}

// CodexProjectedSkill holds a Codex skill directory's SKILL.md and agents/openai.yaml payloads.
type CodexProjectedSkill struct {
	Name      string
	SkillMD   []byte
	AgentYAML []byte
}

// RetiredHarnessCommands names harness commands that were renamed or dropped; sync removes their old copies.
var RetiredHarnessCommands = []string{"verify"}

var harnessCommands = []HarnessCommand{
	{
		Name:         "verify-changes",
		DisplayName:  "Verify Changes",
		Description:  "Run touched-scope gofmt, build, vet, graph check, caps, markdown, and mods checks concurrently",
		ArgumentHint: "[--all] [--test] [--base <ref>] [<path>...]",
		Body: "Run the harness readiness gate with the requested options ($ARGUMENTS).\n\n" +
			"- Prefer the `harness` MCP tool `verify_changes` (mapping `--all`, `--test`, `--base <ref>`, and positional paths).\n" +
			"- Otherwise run: `{{BIN}} review verify $ARGUMENTS`\n\n" +
			"Report pass/fail, each check's status and duration, and any failing output concisely.",
	},
	{
		Name:         "caps",
		DisplayName:  "Quality Caps",
		Description:  "Run static Go cap, nesting, comment, and Markdown lint check on touched files",
		ArgumentHint: "[--base <ref>] [<path>...]",
		Body: "Run the harness static quality-cap and Markdown lint check with the requested arguments ($ARGUMENTS):\n\n" +
			"```bash\n{{BIN}} review simplify $ARGUMENTS\n```\n\n" +
			"Report the checked file count and every finding (`file:line rule [severity] message`).",
	},
	{
		Name:         "fleet",
		CopilotName:  "fleet-sync",
		DisplayName:  "Fleet Sync",
		Description:  "Inspect tailnet harness hosts (default read-only) or sync/install/check across hosts",
		ArgumentHint: "[status|sync] [--check] [--no-pull] [--no-install] [<host>...]",
		Body: "Run tailnet harness fleet status or rollout matching the requested arguments ($ARGUMENTS).\n\n" +
			"- Prefer the `harness` MCP tool `fleet_sync` (default read-only `sync: false`; set `sync: true` only when `sync` is explicitly requested).\n" +
			"- Otherwise run `{{BIN}} remote sync --status` (or `{{BIN}} remote sync` when `sync` is requested), forwarding `--check`, `--no-pull`, `--no-install`, and host names.\n\n" +
			"Report each host's HEAD, pull, install, proxy, Databricks, and overall status.",
	},
	{
		Name:         "lane",
		DisplayName:  "Worktree Lane",
		Description:  "Manage worktree lanes: status, new (with warm Pi), gate, land, or sweep",
		ArgumentHint: "[status | new <slug> [--reuse] | gate [<slug>] | land [<slug>] [--clean] | sweep [--dry-run]]",
		Body: "Run the requested worktree lane lifecycle action ($ARGUMENTS; default `status`).\n\n" +
			"- Prefer the `harness` MCP tool `worktree_lane` (`action`: `status`, `create`, `gate`, `land`, or `sweep`).\n" +
			"- Otherwise run the matching `{{BIN}} worktree <subcommand>` (`status`, `create`, `gate`, `land`, `sweep`).\n\n" +
			"Report the resulting lane table, created path/branch, gate output, or merge-train summary.",
	},
	{
		Name:         "dbx",
		DisplayName:  "Databricks Check",
		Description:  "Check Databricks workspace auth and endpoint health table",
		ArgumentHint: "[--profile <p>] [--refresh] [--discover] [--all] [--full]",
		Body: "Run the Databricks workspace health check for the requested arguments ($ARGUMENTS):\n\n" +
			"```bash\n{{BIN}} databricks check --no-import --no-discover $ARGUMENTS\n```\n\n" +
			"Omit `--no-discover` if `--discover` was requested in `$ARGUMENTS`. Summarize profile auth, serving, and gateway readiness.",
	},
	{
		Name:         "ultra-rotate",
		DisplayName:  "Ultra Rotate",
		Description:  "Pick or preview the next Google AI Ultra / Databricks / Gemini rotation slot",
		ArgumentHint: "[--dry-run] [--tier frontier|deep|standard] [--no-databricks] [--gemini-api]",
		Body: "Run the harness rotation picker with the requested arguments ($ARGUMENTS):\n\n" +
			"```bash\n{{BIN}} gateway ultra-rotate $ARGUMENTS\n```\n\n" +
			"Return the picked model, bucket, exact dispatch flags, and remaining quota percentages.",
	},
	{
		Name:         "route-usage",
		DisplayName:  "Route Usage",
		Description:  "Show token usage and cost rolled up by agent, provider, and model route",
		ArgumentHint: "[--since <dur>] [--by <dim>]",
		Body: "Run the harness cost and usage report with the requested arguments ($ARGUMENTS):\n\n" +
			"```bash\n{{BIN}} usage --cost $ARGUMENTS\n```\n\n" +
			"Present the per-route token, call, and billed/shadow cost summary.",
	},
	{
		Name:         "chat",
		DisplayName:  "Agent Chat",
		Description:  "Read unread peer agent messages or post to @agent / #room in the shared chatroom",
		ArgumentHint: "[@name|#room <text>]",
		Body: "Read or send peer agent chatroom messages matching `$ARGUMENTS`.\n\n" +
			"- If `$ARGUMENTS` is empty: call `harness` MCP `chatroom_read` (or run `{{BIN}} chatroom`).\n" +
			"- If `$ARGUMENTS` starts with `@name` or `#room` followed by text: call `harness` MCP `chatroom_send` (or run `{{BIN}} chatroom --to <target> --text <message>`).\n\n" +
			"Report the unread messages or the sent message sequence number.",
	},
	{
		Name:         "dispatch",
		DisplayName:  "Agent Dispatch",
		Description:  "Spawn a background dispatch, list running dispatches, or cancel one by id",
		ArgumentHint: "[list | cancel <id> | [--agent A] [--pool P] [--tier T] [--runner R] <task>]",
		Body: "Run the requested dispatch action for `$ARGUMENTS`:\n\n" +
			"- `list` (or empty): run `{{BIN}} agents dashboard --tree --status running`\n" +
			"- `cancel <id>`: run `{{BIN}} agents cancel <id>`\n" +
			"- Otherwise: spawn a background dispatch with `{{BIN}} agents dispatch --background` forwarding any allowlisted flags (`--agent`, `--pool`, `--provider`, `--profile`, `--model`, `--tier`, `--effort`, `--runner`, `--workdir`) before `-- <task>`.\n\n" +
			"Report the dispatch id, route, or running dispatch list.",
	},
	{
		Name:         "dag",
		DisplayName:  "Goroutines dag flow",
		Description:  "Show goroutines patterns (single agent) or preview a codegraph split, workflow or plan (subagent)",
		ArgumentHint: "[patterns | split <path>... | workflow [<skill>] | plan <file>]",
		Body: "Run the requested goroutines dag flow, single agent or subagent, for `$ARGUMENTS`:\n\n" +
			"- `patterns` (or empty): summarize the single agent `harness` MCP `run_goroutines` patterns (zero-fork `read`/`grep`/`glob`/`slice`/`select`, `race_group`+`first_k`, `over`+`select` map-reduce, `hedge_after_ms`+`one_failed_eager`, `trigger_rule: \"quorum\"`, `reads`/`owns` RW path leases, named `locks` mutexes, `dedupe_key: \"auto\"`, `pool_limits`, and `detach`/`await_id`).\n" +
			"- `split <path>...`: run `{{BIN}} graph split <path>...` to partition disjoint multi-package lanes.\n" +
			"- `workflow [<skill>]`: run `{{BIN}} workflow inspect` (no skill) or `{{BIN}} workflow inspect <skill>`; `{{BIN}} workflow run <skill>` executes it.\n" +
			"- `plan <file>`: run `{{BIN}} plan run --dry-run <file>`.\n\n" +
			"Prefer single agent `harness` MCP `run_goroutines` whenever 2+ independent reads, searches, slices, or checks overlap.",
	},
}

// IsHarnessCommand reports whether name is a current harness command.
func IsHarnessCommand(name string) bool {
	return slices.ContainsFunc(harnessCommands, func(c HarnessCommand) bool { return c.Name == name })
}

func commandBinary(bin string) string {
	if len(bin) > 0 && bin[0] > ' ' && bin[len(bin)-1] > ' ' {
		return bin
	}
	return cmp.Or(strings.TrimSpace(bin), "claude-code")
}

type commandTemplate struct {
	name string
	file string
	p0   string
	p1   string
	rest []string
}

type commandTemplateSet struct {
	tpls      []commandTemplate
	baseBytes int
	binSlots  int
}

type codexCommandTemplate struct {
	skill     commandTemplate
	agentYAML []byte
}

type codexTemplateSet struct {
	tpls      []codexCommandTemplate
	baseBytes int
	binSlots  int
}

func compileCommandTemplate(name, file string, fm map[string]any, body string) (commandTemplate, int, int, bool) {
	rawFM, err := yaml.Marshal(fm)
	if err != nil {
		return commandTemplate{}, 0, 0, false
	}
	parts := strings.Split(strings.TrimRight(body, "\r\n"), "{{BIN}}")
	parts[0] = "---\n" + string(rawFM) + "---\n\n" + parts[0]
	parts[len(parts)-1] += "\n"
	size := 0
	for _, p := range parts {
		size += len(p)
	}
	t := commandTemplate{name: name, file: file, p0: parts[0]}
	if len(parts) > 1 {
		t.p1 = parts[1]
	}
	if len(parts) > 2 {
		t.rest = parts[2:]
	}
	return t, size, len(parts) - 1, true
}

func buildTemplateSet(tpls []commandTemplate, baseBytes, binSlots int) commandTemplateSet {
	return commandTemplateSet{tpls: tpls, baseBytes: baseBytes, binSlots: binSlots}
}

func writeTemplate(slab []byte, pos int, t *commandTemplate, bin string) int {
	pos += copy(slab[pos:], t.p0)
	if t.p1 == "" && len(t.rest) == 0 {
		return pos
	}
	pos += copy(slab[pos:], bin)
	pos += copy(slab[pos:], t.p1)
	for _, p := range t.rest {
		pos += copy(slab[pos:], bin)
		pos += copy(slab[pos:], p)
	}
	return pos
}

func renderCommandSet(set commandTemplateSet, bin string) []ProjectedCommand {
	b := commandBinary(bin)
	slab := make([]byte, set.baseBytes+set.binSlots*len(b))
	out := make([]ProjectedCommand, len(set.tpls))
	pos := 0
	for i := range set.tpls {
		t := &set.tpls[i]
		start := pos
		pos = writeTemplate(slab, pos, t, b)
		out[i] = ProjectedCommand{Name: t.name, File: t.file, Data: slab[start:pos:pos]}
	}
	return out
}

func compileSkillTemplates(nameOf func(HarnessCommand) string) commandTemplateSet {
	tpls := make([]commandTemplate, 0, len(harnessCommands))
	baseBytes, binSlots := 0, 0
	for _, cmd := range harnessCommands {
		name := nameOf(cmd)
		fm := map[string]any{
			"name":                     name,
			"description":              cmd.Description,
			"argument-hint":            cmd.ArgumentHint,
			"disable-model-invocation": true,
		}
		if t, size, slots, ok := compileCommandTemplate(name, "SKILL.md", fm, cmd.Body); ok {
			tpls = append(tpls, t)
			baseBytes += size
			binSlots += slots
		}
	}
	return buildTemplateSet(tpls, baseBytes, binSlots)
}

var opencodeCommandTemplates = sync.OnceValue(func() commandTemplateSet {
	tpls := make([]commandTemplate, 0, len(harnessCommands))
	baseBytes, binSlots := 0, 0
	for _, cmd := range harnessCommands {
		fm := map[string]any{"description": cmd.Description}
		if t, size, slots, ok := compileCommandTemplate(cmd.Name, cmd.Name+".md", fm, cmd.Body); ok {
			tpls = append(tpls, t)
			baseBytes += size
			binSlots += slots
		}
	}
	return buildTemplateSet(tpls, baseBytes, binSlots)
})

var piCommandTemplates = sync.OnceValue(func() commandTemplateSet {
	tpls := make([]commandTemplate, 0, len(harnessCommands))
	baseBytes, binSlots := 0, 0
	for _, cmd := range harnessCommands {
		if cmd.Name == "dag" {
			continue
		}
		fm := map[string]any{"description": cmd.Description, "argument-hint": cmd.ArgumentHint}
		if t, size, slots, ok := compileCommandTemplate(cmd.Name, cmd.Name+".md", fm, cmd.Body); ok {
			tpls = append(tpls, t)
			baseBytes += size
			binSlots += slots
		}
	}
	return buildTemplateSet(tpls, baseBytes, binSlots)
})

var copilotCommandTemplates = sync.OnceValue(func() commandTemplateSet {
	return compileSkillTemplates(func(cmd HarnessCommand) string { return cmp.Or(cmd.CopilotName, cmd.Name) })
})

var antigravityCommandTemplates = sync.OnceValue(func() commandTemplateSet {
	return compileSkillTemplates(func(cmd HarnessCommand) string { return cmd.Name })
})

var codexCommandTemplates = sync.OnceValue(func() codexTemplateSet {
	tpls := make([]codexCommandTemplate, 0, len(harnessCommands))
	baseBytes, binSlots := 0, 0
	for _, cmd := range harnessCommands {
		fm := map[string]any{"name": cmd.Name, "description": cmd.Description}
		skill, size, slots, ok := compileCommandTemplate(cmd.Name, "SKILL.md", fm, cmd.Body)
		if !ok {
			continue
		}
		agentYAML, err := renderCodexSkillYAML(cmd)
		if err != nil {
			continue
		}
		tpls = append(tpls, codexCommandTemplate{skill: skill, agentYAML: agentYAML})
		baseBytes += size + len(agentYAML)
		binSlots += slots
	}
	return codexTemplateSet{tpls: tpls, baseBytes: baseBytes, binSlots: binSlots}
})

// ProjectOpencodeCommands renders OpenCode global slash commands for ~/.config/opencode/commands/<name>.md.
func ProjectOpencodeCommands(bin string) []ProjectedCommand {
	return renderCommandSet(opencodeCommandTemplates(), bin)
}

// ProjectPiCommands renders Pi prompt templates for ~/.pi/agent/prompts/<name>.md; /dag is the Pi extension's own.
func ProjectPiCommands(bin string) []ProjectedCommand {
	return renderCommandSet(piCommandTemplates(), bin)
}

// ProjectCopilotCommandSkills renders explicit-only Copilot slash commands for $COPILOT_HOME/skills/<name>/SKILL.md.
func ProjectCopilotCommandSkills(bin string) []ProjectedCommand {
	return renderCommandSet(copilotCommandTemplates(), bin)
}

// ProjectAntigravityCommandSkills renders the same explicit-only commands for ~/.gemini/config/skills/<name>/SKILL.md.
func ProjectAntigravityCommandSkills(bin string) []ProjectedCommand {
	return renderCommandSet(antigravityCommandTemplates(), bin)
}

// ProjectCodexCommandSkills renders explicit-only Codex slash-command skills for $CODEX_HOME/skills/<name>/.
func ProjectCodexCommandSkills(bin string) []CodexProjectedSkill {
	set := codexCommandTemplates()
	b := commandBinary(bin)
	slab := make([]byte, set.baseBytes+set.binSlots*len(b))
	out := make([]CodexProjectedSkill, len(set.tpls))
	pos := 0
	for i := range set.tpls {
		t := &set.tpls[i]
		start := pos
		pos = writeTemplate(slab, pos, &t.skill, b)
		skillMD := slab[start:pos:pos]
		aStart := pos
		pos += copy(slab[pos:], t.agentYAML)
		out[i] = CodexProjectedSkill{Name: t.skill.name, SkillMD: skillMD, AgentYAML: slab[aStart:pos:pos]}
	}
	return out
}

func renderCodexSkillYAML(cmd HarnessCommand) ([]byte, error) {
	doc := map[string]any{
		"interface": map[string]any{
			"display_name":      cmd.DisplayName,
			"short_description": cmd.Description,
		},
		"policy": map[string]any{
			"allow_implicit_invocation": false,
		},
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Write(raw)
	return buf.Bytes(), nil
}
