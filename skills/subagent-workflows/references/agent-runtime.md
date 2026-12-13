# Agent runtime reference

How a dispatch runs once it starts: route resolution, drivers, supervision, records, messages and live sessions.
Read the section for the part you are changing or diagnosing.

## Model precedence

`claude-code agents dispatch` and `claude-code gateway resolve` share one route planner
(`internal/provider/routing/pick`); `gateway resolve <agent> --task "<text>"` prints the same plan and its skip
reasons without running anything.

- **Order:** a typed `--model` (or `--provider`, `--profile`, `--runner`) overrides the agent's pin; with none, the
  pin decides. A typed `--tier` or pool drops the pin and selects tier rotation. With no tier, the planner classifies
  the task text.
- **Typed model:** never substituted. Every other model is skipped with `explicit model ... cannot be substituted`,
  and an unserved model fails with the served ids listed.
- **Fallback:** [fallback policy](agent-verbs.md#fallback) decides
  which candidates may follow the lead.

## Drivers

Each agent has one driver behind the `Driver` interface in `internal/core/subagents` (`Start`, `Version`,
`Runners`, `Abilities`); `internal/driver/registry` holds them by agent and runner.

| Agent | Package | Runners | How it runs |
| --- | --- | --- | --- |
| `claude` | `internal/driver/claude` | `cli` | The vendor CLI headless over stream-json |
| `codex` | `internal/driver/codex` | `cli` | The vendor CLI; routes and credentials are resolved above it |
| `copilot` | `internal/driver/copilot` | `sdk` | The vendor Go SDK; no other package imports it |
| `gemini` | `internal/driver/gemini` | `cli` | The `agy` CLI headless |
| `opencode` | `internal/driver/opencode` | `serve`, `cli` | A warm `opencode serve` pool, or `opencode run` |
| any of the five | `internal/driver/pi` | `pi` | The Pi coding agent over RPC; it reports the asked agent, never `pi` |

Harness code mode requires the Pi runner. Check `Runners()` and `Abilities()` for driver support and `agents abilities`
for live verification: Claude's native fan-out is verified on runner `cli` (`--ability fan_out=native --runner cli`;
the driver lifts the roster's Agent disallow when it applies); Copilot's native fleet fan-out is listed but not yet
verified; Gemini lists no native ability.

A session handle streams normalized events (`text`, `thinking`, `tool_use`, `tool_result`, `usage`, `status`,
`error`, `done`), accepts a steer message and a cancel, and returns a `Completion` with partial output on failure.

## Supervision

The supervisor in `internal/dispatch/exec` runs each dispatch over its hops in order, under the budgets on the
launch (a zero budget is off; `agents dispatch` sets none, so a run lasts until the agent ends or you interrupt it):

- **stall:** silent before any output. **idle:** silent after output or a tool call. **deadline:** wall clock.
  Every event resets the silence timer; thinking counts as progress.
- **Salvage:** on any cutoff or cancel it keeps streamed text and thinking as `partial_output`, lists `changed`
  files from `git status --porcelain` in the workdir, names the budget in `limit`, and writes the record before the
  process ends.
- **Hops:** a hop that never started, a stall, or a retryable error (`auth`, `rate_limit`, `quota`, `transient`,
  `timeout`) moves to the next hop; an idle or deadline cutoff after start keeps its work and stops.
- **Children:** the completion lists `children_running`, dispatches whose trace names it as parent and still run.
  The parent is not finished while that list is non-empty.
- **Takeover:** `Supervisor.Takeover` starts a successor in the prior's workdir and lane (and session, when agent
  and runner match), prefaced with the prior's status, limit, changed files and the last 4000 bytes of partial
  output; `trace.takeover_of` names the prior. An unusual takeover is noted (`prior_running`, `prior_ok`,
  `no_cutoff`); the note only reports.

What it means for a brief: ask for edits on disk as they happen, a progress line between long steps, and a done check
a successor can run from the files alone.

## Records

A dispatch id is `<UTC stamp>-<agent>`. Records live in the state directory's `dispatch/`:

- `<dispatch id>.json`: the `Dispatch` record (`schema: 2`), rewritten atomically at start, at each hop start and at
  the end. Environment values never reach it; `launch.env_names` lists names only.
- `<dispatch id>.events.jsonl`: one stream envelope per event, appended as it arrives.
- `<dispatch id>.sock`: a held live session's socket, in the live registry's directory.

| Field | Read it for |
| --- | --- |
| `status`, `error_kind`, `error` | How the attempt ended |
| `fail_kind` | `availability` for a retryable error kind, `canceled` for a cancel |
| `limit` | Which budget cut it off: `budget`, `limit`, `observed`, `unit`, `reason` |
| `request`, `route` | The requested route versus the hop whose outcome the record reports; report the latter |
| `plan.hops` | Every hop tried, in order, with how each ended |
| `abilities` | Each binding: `asked`, `used`, `applied`, `reason` |
| `partial_output` | Text and thinking from an attempt that did not end `ok` |
| `changed` | Paths from `git status` in the workdir at the end |
| `trace` | `run`, `order`, `stage`, `step`, `dispatch`, `parent`, `lane`, `takeover_of` |

For listing, reaping, tracing (`agents trace`), streaming (`agents tail -f --text-only`), or targeting a paired remote
host (`--peer <name>` via `remote devices`), see the [CLI verbs](agent-verbs.md#verbs).

### Status words

From `internal/core/status` and `internal/core/meter`, one vocabulary per kind:

- **Dispatch status:** `running`, `ok`, `failed`, `canceled`, `lost`. It is the attempt's end, not the step's
  verdict: an `ok` attempt whose diff fails your check makes the step `failed`.
- **Error kind:** `auth`, `rate_limit`, `transient`, `fatal`, `quota`, `timeout`, `canceled`, `usage`, `schema`,
  `context`.
- **Budget:** `deadline`, `stall`, `idle`, `output`, `context`, `tokens`, `cost`, `turns`, `spend`, `children`,
  `depth`, `leaves`.
- **Work status** (run, order, stage, step, plan task): `pending`, `ready`, `blocked`, `running`, `passed`,
  `failed`, `stopped`, `skipped`, `canceled`.
- **Hand-back status:** `DONE`, `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`, `BLOCKED`.
- **Check verdict:** `pass`, `fail`, `not_run` (with a reason). **Review verdict:** `SHIP`, `FIX REQUIRED`, `BLOCK`,
  `unjudged`.
- **Contract state:** `opened`, `working`, `verified`, `closed`, `failed`.

## Messages

`claude-code agents msg` carries messages between sessions and agents (`internal/dispatch/coord`, stored under the state
directory's `coord/`). `@name` is one member's inbox; `#name` is a room. A message is peer information, never a
user instruction.

- Send: `agents msg @<name>|'#<room>' "<text>|-" --from <you> [--type note|status|done|question|answer]`. Quote
  `'#room'`: the shell reads a bare `#` as a comment.
- Read unread: `agents msg --from <you>`. History of one chat: `agents msg @<name>` (`--limit N`, default 20).
- Claims (`agents claims --add|--rm|--ls`), owner asks (`agents asks --post|--resolve|--ls`) and shared failures
  (`agents failures --report|--claim|--done|--ls`) are advisory records; they report, and never stop an edit.

## Live sessions

`internal/dispatch/live` holds a started session open behind a local socket (`<dispatch id>.sock`) so later turns
reuse it. By default it holds at most 4 sessions (a full registry is a result the caller handles, not an error), an
idle session closes after 10 minutes, and a request that arrives while a turn is running is stored rather than lost.
