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

"Agents > Usage" shows `claude-code usage --format json` (about 2.5 s per run), refreshed every
`agentsView.usageRefreshSeconds` only while the view is visible (a tick is skipped while a run is in flight), plus a
refresh button.

- Plan quotas: one row per provider window with account, plan, a used-percent bar, credits, a live "resets in"
  countdown and the state badge (ok, warn, exceeded).
- Agents: one card per agent with tokens, turns and sessions; expand for the per-model breakdown and daily token bars.
- API keys (tokens): grouped by provider/profile, collapsed by default; expand for each model's today, last 30 days
  and all-time tokens.
- Footer: window days, peak input tokens per minute, billing mode.

The extension adds no code actions, completions, hovers or lenses, and never types into a session.

| Setting | Default |
| --- | --- |
| `agentsView.claudeCodePath` | `~/.claude/bin/claude-code` |
| `agentsView.refreshSeconds` | `2` (Tasks) |
| `agentsView.usageRefreshSeconds` | `60`, minimum `15` (Usage) |
