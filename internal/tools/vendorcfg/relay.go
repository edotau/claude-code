package vendorcfg

import (
	"fmt"
	"strings"
)

// Relay describes one agents/<name>.md wrapper that only forwards its brief to `agents dispatch --agent <name>`.
type Relay struct {
	Name        string
	Title       string
	Color       string
	Description []string
	Note        string
}

// relayFlags are the dispatch flags a relay forwards when its caller names them.
var relayFlags = []string{
	"--workdir <dir>", "--model <id>", "--tier <fast|standard|deep|frontier>",
	"--effort <minimal|low|medium|high|xhigh>", "--pool <auto|claude|native|hybrid|databricks>", "--fallback <mode>",
	"--provider <p>", "--profile <p>", "--account <handle>", "--auth <mode>", "--oauth", "--apikey", "--runner <r>",
	"--role <r>", "--session <id>", "--ability <k[=v]>", "--timeout <d>", "--tools <true|false>",
	"--format <text|json>", "--direct",
}

// claudeRelay stands in for agents/claude.md on every other host, where a claude task is always a dispatch.
var claudeRelay = Relay{
	Name: "claude", Title: "Claude", Color: "blue",
	Description: []string{
		"General-purpose worker on Claude via claude-code agents dispatch --agent claude. Use it to implement, research,",
		"simplify or review one scoped task; planning belongs to the Plan agent.",
	},
}

// Relays lists the generated wrappers in agents/, in name order.
func Relays() []Relay {
	return []Relay{
		{
			Name: "codex", Title: "Codex", Color: "red",
			Description: []string{
				"Thin forwarding wrapper to Codex via claude-code agents dispatch --agent codex. Use proactively for cross-family code",
				"or plan reviews, second-pass root-cause debugging, or delegated implementation tasks.",
			},
		},
		{
			Name: "copilot", Title: "Copilot", Color: "cyan",
			Description: []string{
				"Thin forwarding wrapper to Copilot via claude-code agents dispatch --agent copilot. Use for delegated implementation,",
				"mechanical edits, and worktree lane tasks.",
			},
		},
		{
			Name: "gemini", Title: "Gemini", Color: "purple",
			Description: []string{
				"Thin forwarding wrapper to Gemini (agy) via claude-code agents dispatch --agent gemini. Go-to research arm (not",
				"exclusive): codebase scouting, wide sweeps, external docs, deep synthesis, and scientific-literature/genomics plugins.",
			},
			Note: "\"on Google\" is `--pool native`",
		},
		{
			Name: "opencode", Title: "OpenCode", Color: "yellow",
			Description: []string{
				"Thin forwarding wrapper to OpenCode (or Pi via --runner pi) via claude-code agents dispatch --agent opencode. Use for",
				"delegated coding, documentation, and worktree lane tasks.",
			},
			Note: "\"on Pi\" is `--runner pi`",
		},
	}
}

const relayBody = `# %[1]s

Forward the caller's brief to %[1]s through ` + "`claude-code agents dispatch --agent %[2]s`" + ` and return its output verbatim.
The dispatched process has its own tools, model and route and does the work; this turn only relays it.

- **Already on %[1]s** (the host CLI is %[1]s, or ` + "`$CLAUDE_CODE_DISPATCH_ID`" + ` ends with ` + "`-%[2]s`" + `): do not
  dispatch. Reply ` + "`Already on %[2]s; run directly on host.`" + `
- **Flags:** take routing flags out of the brief and pass them on the command line; the rest of the brief goes unchanged.
  A route named in words is a flag too: "on Databricks" is ` + "`--pool databricks`" + `%[3]s.
  Set no flag the caller did not name, so the gateway planner picks the route. Flags that forward:
%[4]s
- **Failure:** return the exact error. The caller decides whether to retry, switch agents or take over; the task never
  runs on the host instead.
- Start each shell call's description with ` + "`%[2]s:`" + `.

A bounded task is one foreground call:

` + "```bash" + `
claude-code agents dispatch --agent %[2]s --timeout 15m -- - <<'BRIEF'
<caller brief>
BRIEF
` + "```" + `

A long task, or one asked for with ` + "`--background`" + `, starts detached. Repeat the second call while the result shows it
running; when the caller wanted only the id, stop after the first:

` + "```bash" + `
claude-code agents dispatch --background --agent %[2]s --timeout 15m -- - <<'BRIEF'
<caller brief>
BRIEF
claude-code agents wait --timeout 9m30s <id>; claude-code agents result <id>
` + "```" + `
`

// Body renders the wrapper's prompt.
func (r Relay) Body() string {
	note := ""
	if r.Note != "" {
		note = ", " + r.Note
	}
	return fmt.Sprintf(relayBody, r.Title, r.Name, note, wrapFlags(relayFlags, 118))
}

// File renders agents/<name>.md: the typed frontmatter a Claude host reads, then Body.
func (r Relay) File() string {
	return fmt.Sprintf("---\nname: %s\ndescription: >-\n  %s\ncolor: %s\ntools: [Bash]\nmodel: haiku\nmaxTurns: 100\nomitClaudeMd: true\n---\n\n%s",
		r.Name, strings.Join(r.Description, "\n  "), r.Color, r.Body())
}

// wrapFlags joins flags as code spans, indented under a list item and wrapped at width.
func wrapFlags(flags []string, width int) string {
	var b strings.Builder
	line := " "
	for i, f := range flags {
		word := " `" + f + "`"
		if i < len(flags)-1 {
			word += ","
		} else {
			word += "."
		}
		if len(line)+len(word) > width {
			b.WriteString(line + "\n")
			line = " "
		}
		line += word
	}
	b.WriteString(line)
	return b.String()
}
