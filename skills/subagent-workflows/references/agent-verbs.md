# Agent CLI verbs — shared skeleton

Dispatch choice and relay behavior: `../SKILL.md` → Leaf types and External relay contract.
Check `claude-code agents <verb> -h` or `claude-code <agent> <verb> -h` for exact arguments.

## Verbs

`agents dispatch` accepts a typed JSON file, stdin (`-`), or a plain task after `--`.

| Command | Purpose |
| --- | --- |
| `claude-code <agent> [flags] [args…]` | Launch; `-- <args…>` forces native CLI passthrough. |
| `agents dispatch` | Run one task; `--overlay` sets its route, `--background` detaches. |
| `<agent> review` | Review a diff; `--base`, `--commit`, `--pr` or default `--uncommitted`. |
| `<agent> transfer` | Hand over a session; `--source` selects it, `--wait` follows. |
| `agents status` | Inspect an id or `--agent`; `--all` includes other repos. |
| `agents result` | Read a result; `-f` follows, `--events` streams, `--save` writes it. |
| `agents cancel` | Interrupt a job; `--lost --dry-run` previews stale-record cleanup. |
| `agents brief` | Render `--task <file>` with repeated `--own`; `--path` reserves a fresh brief. |
| `agents label` | Print the model prefix for the leaf description. |
| `agents wait` | Wait for ids; `--timeout` bounds waiting, `--progress` reports activity. |
| `agents tree --files` | Inspect live sessions and owned dirty files. |
| `doctor agent <a>` | Diagnose the agent's binary, login and route. |
| `<agent> profile`, `catalog` | Inspect pins and served models. |
| `agents dispatch --waves <plan>` | Execute plan waves; `--dry-run` previews dependencies. |
| `agents diff` | Inspect changes; `--path` scopes, `--check` validates, `--verify <id>` checks routing. |
| `agents format --path <files>` | Apply scoped formatters; `--dry-run` previews. |
| `agents find <pattern>` | Search content, paths or Go symbols; `--callers` is name-based. |

An id is an exact dispatch id or unique prefix. Launching with `--background` returns the job id.
Detailed result formats and flags belong to CLI help, not copied schemas.
Validation scope: `rules/testing-guidelines.md` → Several worktrees.

## Headless `dispatch` flags and overlay keys

Use `claude-code agents dispatch [--pool claude|native|hybrid|databricks|auto] [--agent <agent>] -- <task>` (or
`--overlay '{"pool":"…"}'`); omitting both uses `routing.pool` (default `claude`, rotating Claude models across
Anthropic and Databricks via `pi`/CLI), and stdin uses `-`. A bare positional is read as a JSON file, so plain task text follows `--`.
Overlay keys, defaults and inheritance: `rules/overlay.md`.
Flags and lifecycle: [cost-routing.md](cost-routing.md) → Dispatch flags and lifecycle.

- `--workdir` selects the checkout; `--brief` carries task-only JSON (`prompt`, `own`, `report`, `verify`,
  `contract`, `action`; unknown key exits 2 naming nearest; Go runs `verify` once after ok non-remote runs without
  changing run status); `--attach` adds context.
- `--dry-run` prints resolved agent, route, hops, overlay and canonical argv with no record or model call (not with
  `--live`, `--batch`, `--job`). `--overlay '{"agents":<json>}'` defines agents inline (incompatible with `host`).
- `--batch <jsonl> --jobs N` runs explicit batches (`id`, `plan_task` + brief keys); `--waves <plan>` uses plan
  dependencies; `--loop "<goal>"` (top-level only) plans rounds on `--loop-planner` (claude), runs on `--batch`,
  retries a failed part once on claude (not a typed model or `"fallback":"none"`), saves state in
  `state/harness/ask/loops/<id>.json` (`--loop-resume <id>`).
  Inspect `--wave`, `--status`, `--fresh`, `--gate` and `--profiles` in help before use.
- `--session` resumes a session; `--retry` replays a recorded dispatch. Recovery authority:
  `../SKILL.md` → Gotchas. A budget-ended task gets a narrower new dispatch (R34), not a retry.
- Interactive launch flags are distinct; inspect `<agent> -h`. `--print-env` previews launch resolution,
  `--docs` prints vendor help. For codex and copilot, `databricks -p <p>` selects the profile; everything after `--`
  passes to the vendor CLI untouched. `claude-code agents sync [--agent a] [--dry-run|--check]` projects agents and
  instructions; `agents list` prints CLI agents and capabilities (not the subagent roster); `agents watch [--once
  --state]` lists stale jobs and next actions; `agents dashboard` redraws live; `agents dispatch <file.json>
  [--dry-run]` runs a typed pipeline file (`rules/overlay.md` → Pipeline / Stage / Dispatch).

## Procedure

Choose once, run once, observe and report through `../SKILL.md` → External relay contract.
Fallback: [cost-routing.md](cost-routing.md) → Fallback.

## Carried dispatch details

Command, waits, refusals and takeover: `rules/agent.md` → Carried asks.
As an Agent leaf instead, pick the type (`agents/<type>.md`); its own CLI on its own login stays reachable here
(`claude-code <agent> …`, overlay `{"runner":"cli"}`). Codex handles cross-family review, plan vetting and delegated
edits (`claude-code codex review` for a diff), gemini research and codebase sweeps, opencode code and docs work,
copilot test repair and mechanical edits.
`agents wait --progress` shows a Pi leaf's `compacting` or `retrying` phase instead of `quiet`; the idle limit applies.
Default leaf route: `../SKILL.md` → Carried dispatch. `Agent: claude` in a wave plan runs a headless claude ask.
Copilot repair briefs name `rules/testing-guidelines.md` → TEST and use overlay `"tools":true`.
