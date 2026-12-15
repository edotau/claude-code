package templates

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/scan"
)

const scanIntro = `# Scan Gate Index (` + "`internal/hooks/scan`" + `)

What is on the deny and ask lists of the ` + "`PreToolUse`" + ` scan gate (default gate: ` + "`auto`" + `). Full deny is the
` + "`settings.json`" + ` deny rows (plus each host agent's native deny grants) plus the list compiled into ` + "`.hookd`" + `;
a call no entry names is allowed.

| Source | File / Env | A change takes effect |
| --- | --- | --- |
| Gate mode | ` + "`SCAN_GATE=auto\\|on\\|strict\\|off`" + ` (or ` + "`--scan-gate`" + ` per agent launch) | On the next tool call |
| Owner's rows | ` + "`settings.json`" + ` → ` + "`permissions.deny`, `ask`, `allow`" + ` | On the next tool call |
| Antigravity preset & grants | ` + "`~/.gemini/config/config.json`" + ` → ` + "`.userSettings`" + ` (` + "`gemini`" + `) | On the next tool call |
| Copilot preset & URLs | ` + "`$COPILOT_HOME/settings.json`" + ` + ` + "`COPILOT_ALLOW_ALL`" + ` (` + "`copilot`" + `) | On the next tool call |
| Codex policy & rules | ` + "`$CODEX_HOME/config.toml`" + ` + ` + "`$CODEX_HOME/rules/*.rules`" + ` (` + "`codex`" + `) | On the next tool call |
| OpenCode permissions | ` + "`$OPENCODE_CONFIG_DIR/opencode.jsonc`" + ` + ` + "`OPENCODE_AUTO_APPROVE`" + ` (` + "`opencode`" + `) | On the next tool call |
| Compiled list | ` + "`internal/assets/settings/deny.json`" + ` | After a rebuild and ` + "`make install`" + ` |

Gate modes (` + "`SCAN_GATE`" + `, alias ` + "`CLAUDE_CODE_SCAN_GATE`" + `): ` + "`auto`" + ` (default) enforces all denies and follows the host
permission preset on asks (relaxing non-explicit asks under Antigravity Turbo, Copilot ` + "`allow-all`" + `, Codex
` + "`approval_policy = \"never\"`" + `, OpenCode ` + "`--auto`" + `, or ` + "`bypassPermissions`" + `); ` + "`on`" + ` (` + "`default-gate`" + `)
enforces every deny and ask unconditionally; ` + "`strict`" + ` emits ` + "`force_ask`" + ` on Antigravity and OpenCode; ` + "`off`" + `
defers completely to the host agent.

Bash deny and ask rows also judge the shell text of the harness code-mode tools
(` + "`" + `run_script` + "`" + `, ` + "`" + `ctx_execute` + "`" + `, ` + "`" + `ctx_batch` + "`" + `, ` + "`" + `run_goroutines` + "`" + `; shell or unset
language only), and an allow row for them is unchanged.

"Built" says whether this build of the scan can apply the entry. Nothing here reaches an agent other than Claude
until the installed ` + "`.hookd`" + ` holds the scan: ` + "`.hookd --describe`" + ` then lists ` + "`scan`" + ` on ` + "`PreToolUse`" + `.
`

const scanLimits = `## Limits

- The checks read file-edit calls (including Claude, Antigravity, Copilot, OpenCode, and Codex ` + "`apply_patch`" + `)
  and shell command text. A file written indirectly by a shell command is not seen.
- A row sees the command text only: a footer in a message file (` + "`git commit -F`" + `) passes.
- A broken ` + "`settings.json`" + ` or a scan past its deadline gives no verdict, and the agent's own mode decides.
`

// ScanIndex renders docs/reference/scan.md from the compiled list and the template layered over configDir's settings.
func ScanIndex(configDir string) (File, error) {
	const source = "internal/assets/settings/deny.json and settings.json"
	list, err := scan.CompiledList()
	if err != nil {
		return File{}, err
	}
	raw, err := assets.LayeredSettings(configDir)
	if err != nil {
		return File{}, err
	}
	rows, err := scan.Load(raw)
	if err != nil {
		return File{}, err
	}
	var b strings.Builder
	b.WriteString(scanIntro)
	b.WriteString("\n## Deny list\n\n| Entry | Stops | Source | From | Built |\n| --- | --- | --- | --- | --- |\n")
	scanRows(&b, rows.Deny, list.Deny)
	scanEntries(&b, list.Deny, "deny", rows.Deny)
	b.WriteString("\n## Ask list\n\nClaude, Antigravity (`gemini`), Copilot (`copilot`), and OpenCode (`opencode`) prompt the owner (`ask`, or\n`force_ask` on `gemini`/`opencode` under `SCAN_GATE=strict`). Codex `PreToolUse` hooks reject `ask`, so unrelaxed\nasks block there while `SCAN_GATE=auto` relaxes non-explicit asks under `approval_policy = \"never\"`.\n\n")
	b.WriteString("| Entry | Asks before | Source | From | Built |\n| --- | --- | --- | --- | --- |\n")
	scanRows(&b, rows.Ask, nil)
	scanEntries(&b, list.Deny, "ask", nil)
	b.WriteString("\n## Allow list\n\nA compiled allow is answered to every agent and comes before any ask; deny still wins.\n\n")
	b.WriteString("| Entry | Allows | Source | From | Built |\n| --- | --- | --- | --- | --- |\n")
	scanRows(&b, rows.Allow, nil)
	scanEntries(&b, list.Allow, "allow", nil)
	b.WriteString("\n## Proposed\n\nDrafts. The scan applies none of them until the owner moves one into `deny`.\n\n")
	b.WriteString("| Entry | Would stop | From | Verdict |\n| --- | --- | --- | --- |\n")
	for _, e := range list.Proposed {
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", e.ID, cell(e.Why), cell(e.From), e.Verdict)
	}
	b.WriteString("\n" + scanLimits)
	return File{Name: "scan.md", Source: source, UsedBy: "Readers of the deny and ask lists", Body: b.String()}, nil
}

// scanRows lists the owner's rows, leaving out one a compiled entry also holds: that entry's line counts it.
func scanRows(b *strings.Builder, rows []scan.Rule, entries []scan.Entry) {
	for _, r := range rows {
		if slices.ContainsFunc(entries, func(e scan.Entry) bool { return slices.Contains(e.Rows, r.Row) }) {
			continue
		}
		fmt.Fprintf(b, "| `%s` | The call the row names | `settings.json` | owner | yes |\n", r.Row)
	}
}

// scanEntries lists the compiled entries whose verdict names list ("deny" or "ask").
func scanEntries(b *strings.Builder, entries []scan.Entry, list string, owned []scan.Rule) {
	for _, e := range entries {
		if !strings.Contains(e.Verdict, list) {
			continue
		}
		source, built := "compiled check", "yes"
		if e.Check != "" && !scan.Built(e.Check) {
			built = "no"
		}
		if len(e.Rows) > 0 {
			also := 0
			for _, r := range owned {
				if slices.Contains(e.Rows, r.Row) {
					also++
				}
			}
			source = fmt.Sprintf("compiled rows (%d); %d also in `settings.json`", len(e.Rows), also)
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s |\n", e.ID, cell(e.Why), source, cell(e.From), built)
	}
}

// cell keeps free text inside one Markdown table cell.
func cell(text string) string {
	return strings.ReplaceAll(text, "|", `\|`)
}
