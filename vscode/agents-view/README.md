# Agents view

Activity-bar container "Agents" with two webview views.

## Tasks

"Agents > Tasks" shows one collapsible card per Claude Code task, grouped by session (this machine's live sessions
first; idle sessions older than 24 h sit behind "Show older").

- Subagents: status, model, elapsed, tokens; expand for steps and the final result.
- Dispatches (`agents dispatch`): task, route, usage, log tail; Show result and Cancel actions.
- Background shells: command and the last 40 lines of output.

Data comes from `claude-code agents dashboard --tree --format json`, polled only while the view is
visible.

## Usage

The Agents view has a Tasks / Usage toggle at the top; the Usage pane shows `claude-code usage --format json`
(about 2.5 s per run) as flat rows, refreshed every `agentsView.usageRefreshSeconds` (skipping a tick while a run is
in flight), plus a refresh button, a status bar
segment, and an editor tab (`Agents View: Open Usage in Editor` / `agentsView.openUsageTab`):

- Status bar segment: shows the first quota row's used/left percentage and live reset countdown, or falls back to
  billed/shadow spend and total tokens when `quotas` is empty; clicking opens the Usage pane or editor tab per
  `agentsView.usageOpenIn`.
- Plan quotas: one row per provider window with account, plan, a used-percent bar, credits, a live "resets in"
  countdown and the state badge (ok, warn, exceeded).
- Agents: one card per agent with tokens, turns and sessions; expand for the per-model breakdown and daily token bars.
- API keys (tokens): grouped by provider/profile, collapsed by default; expand for each model's today, last 30 days
  and all-time tokens.
- Footer: window days, peak input tokens per minute, billing mode.

The extension adds no code actions, completions, hovers or lenses, and never types into a session. Existing
`claudeCodeAgents.*` settings (`binary`, `usageRefreshSeconds`, `usageShow`, `usageOpenIn`,
`usageStatusBarAlignment`, `usageStatusBarPriority`) are honored as fallbacks when `agentsView.*` is unset.

If VS Code drops the linked extension from `extensions.json` or flags it in `.obsolete`, check with
`claude-code doctor vscode` and repair with `claude-code configure vscode --apply`.

| Setting | Default |
| --- | --- |
| `agentsView.claudeCodePath` | `~/.claude/bin/claude-code` |
| `agentsView.refreshSeconds` | `2` (Tasks) |
| `agentsView.usageRefreshSeconds` | `60`, minimum `15` (Usage) |
| `agentsView.usageShow` | `used` (`used` or `left`) |
| `agentsView.usageOpenIn` | `sidebar` (`sidebar` or `editor`) |
