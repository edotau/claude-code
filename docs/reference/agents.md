---
scope: harness
---

# Agents Reference: Runners, Drivers and Dispatch

The driver contract, runners, abilities, the dispatch record, mods and every `agents` flag. What an agent needs day
to day is the rule: [rules/agents-providers.md](../../rules/agents-providers.md).

How the harness starts work on a vendor CLI. Design: `plans/claude-code/archive/2026-12-04-schema-drivers-runtime.md`.

## Vocabulary

- **Agent:** one of five vendor CLIs, `claude`, `codex`, `copilot`, `gemini`, `opencode` (`route.AgentID`).
- **Runner:** how an agent is executed: `cli`, `pi`, `serve`, `sdk`, `http` (`route.Runner`; `auto` is request-only).
- **`pi` is a runner, never an agent.** A Pi driver is built for one agent and reports that agent.
- `coworker` is retired: no agent, runner or driver carries the name.
- `agents/*.md` is the subagent roster: `claude.md` is the general-purpose in-context worker, `Plan.md` and `Explore.md`
  override the host's built-in `Plan` and `Explore` agents, and `codex.md`, `copilot.md`, `gemini.md`, `opencode.md` are
  thin vendor wrappers. In-context agents use `disallowedTools:` rather than an exclusive `tools:` allowlist so they
  inherit MCP tools, `Skill`, `ToolSearch`, and `TodoWrite`. Each thin wrapper keeps `tools: [Bash]`, `model: haiku`,
  and `omitClaudeMd: true` because it only runs the forwarding `Bash` turn.

## Which provider runs a subagent

| Launch path | Provider and profile | What picks the model |
| --- | --- | --- |
| In-context subagent (the host's `Agent` tool: `claude`, `Plan`, a wrapper's own loop) | The host session's, always | `model:` in `agents/<name>.md` or the tool's `model`: a tier on that provider |
| Dispatched leaf (`claude-code agents dispatch`) | The gateway planner's route: the agent's pin, or `--pool`, `--provider`, `--profile` | `--model` or `--tier`, else the route's |

- A first-party session (its environment has no `ANTHROPIC_BASE_URL`) runs every in-context subagent on Anthropic,
  whatever other providers are signed in. A session launched on a profile through the loopback proxy runs them on
  that profile.
- A dispatch never inherits the host session's provider, so any session reaches any signed-in provider.
  `claude-code gateway resolve <agent> [--pool P]` prints the route a dispatch would take.
- Thin wrapper frontmatter (`model: haiku`, `tools: [Bash]`) governs only the wrapper's outer forwarding turn, never the
  dispatched target's model or tools: `claude-code gateway` picks the target model (override with `--pool native` /
  `--provider google`, `--pool databricks`, `--tier deep|frontier`, or `--model <id>`), and dispatches run with full
  native tools (`--tools=true` default).
- Work that must run on another provider than the host's goes through `agents dispatch`: from Bash with
  `--background`, or through a roster agent that relays it (`agents/claude.md` → Relay Dispatch; the four wrappers
  always dispatch). Name the pool, provider or profile in the request and the agent passes it as a flag.
- Owner default (2026-12-07): fan-out leaves—and any dispatch when the Databricks arm, Databricks pool, or
  Databricks models are requested—must use Databricks serving-endpoint models (`/serving-endpoints` only, never AI
  Gateway or first-party pins). Pass `agents dispatch --pool databricks` (or have the `claude` agent relay); an
  in-context leaf in a non-Databricks session runs on the host's provider. Preview the served model id with
  `claude-code gateway resolve <agent> --pool databricks`.
- To see what ran: `claude-code agents dashboard --tree --status running` lists each leaf's served model id and
  `provider·profile`.

## The one contract (`internal/core/subagents`)

Every driver implements `Driver`:

| Method | Returns |
| --- | --- |
| `Agent()` | The agent it runs (a Pi driver returns the requested agent) |
| `Runners()` | The runners it serves |
| `Abilities()` | Its native `AbilityRow`s |
| `Start(ctx, LaunchSpec)` | A `SessionHandle`: `Events`, `Steer`, `Cancel`, `Wait`, `Close` |
| `Version(ctx)` | The vendor binary's version |

`LaunchSpec` is fully resolved: route, workdir, prompt, tools, live, budget, ability plans. A driver selects no route
and reads no credential; `Env` is launch-only and never reaches a record. `Wait` returns partial output on failure.

## Drivers and their runners (`internal/driver/*`)

| Package | Agent | Runners | Mechanism |
| --- | --- | --- | --- |
| `driver/claude` | claude | `cli` | Vendor CLI headless over stream-json |
| `driver/codex` | codex | `cli` | Vendor CLI |
| `driver/copilot` | copilot | `sdk` | Copilot Go SDK; no other package imports it |
| `driver/gemini` | gemini | `cli` | `agy` CLI headless |
| `driver/opencode` | opencode | `serve`, `cli` | Warm `opencode serve` pool (stops after 15 min with no session, restarts on the next lease; backoff after a failed spawn or a server that dies before a health check passes) with leased sessions; `opencode run` |
| `driver/pi` | any agent | `pi` | Pi coding agent over RPC |
| `dispatch/exec` (`NewHTTP`) | any agent | `http` | One streaming request to the loopback proxy; no vendor CLI |

`driver/registry.New(drivers...)` indexes drivers by agent and runner; two drivers for one pair is an error. It
imports no driver package: the caller builds each driver with its constructor and passes it in.

A stage `output` schema (`LaunchSpec.OutputSchema`) on runner `pi` loads a per-run `-e handback.js` extension whose
`handback` tool takes the schema as parameters; its arguments become `Completion.Answer`. On the warm pool the
worker's own extension does the same per turn: `PoolRequest.Schema` registers `handback` and `PoolRequest.System`
appends the system prompt (`before_agent_start`), and the next `new_session` drops both. Other runners, and a Pi
model that skips the tool, return through trailing JSON (`workflow.DecodeHandback`).

A Pi run keeps a session like the other runners: its record carries `session_id`, the file lives under
`state/pi/sessions/`, and `--session <id>` from the same working directory continues it (a warm worker's turn and a
cold run share that directory).

The daemon's warm Pi pool reads its bounds from the active agent pool's leaf tier (`agent_pools`,
`docs/reference/providers.md`): at most `max_workers` workers (12), and a worker idle for `idle_ttl_seconds` (600) is stopped
by a timer until `warm_workers` (2) are left. A burst above the cap still starts a worker for each turn and stops
the extra ones on release. A pooled turn with `--session <id>` loads that session's file through Pi's
`switch_session` when the file exists; an id with no file starts cold under that id. A session change an extension
cancels fails the turn. `Steer` is not supported on a pooled turn.

**When Pi may be a cell's default runner.** `--runner pi` is opt-in. A cell (agent, provider, model family) gets Pi as
its default only after `claude-code doctor live --cell <agent>@<provider>/pi --runs 50 [--model M]` reports it
verified: every Pi run right on read and edit briefs (judged by the answer or the edited file, not the status), no
Pi run longer than twice the own runner's longest, no silence over 30 s inside a run, and the same record fields.
The check only reports; a cell that fails keeps its own runner.

## Abilities and `Bind`

Abilities: `fan_out`, `code_mode`, `code_only`. `Registry.Bind(ability, via, route)` decides who implements one:

- `via` empty or `harness`: the harness's own implementation (the default). `fan_out` fits any route;
  `code_mode` and `code_only` need runner `pi` (using Pi's `builtin:codemode` QuickJS sandbox, or a custom `CodeModeExt`).
- `native`: the route agent's own row (`opencode` enables QuickJS codemode via `OPENCODE_FLAGS=full_codemode`); a named
  agent id binds that agent's row.
- Multi-language codemode (`bash`, `sh`, `python`, `javascript`, `go`) and Meta-MCP tool composition are available to
  any agent via `claude-code agents codemode --mcp` (`run_script`, `list_tools`, `search_tools`, `describe_tool`,
  plus a loopback RPC bridge for `import codemode`, `CODEMODE_JS`, and
  `--call`/`--store`/`--load`/`--swarm`) or `--exec` (`mods/codemode`).
  Batch Pi leaf fan-out (`agents codemode --swarm` / `/swarm`) reads `agent_pools.leaf`, runs with
  cooldown retry and profile spread, and reuses completed parent-keyed leaves from `state/dispatch/` when
  `resume` is enabled (`--swarm-status [parent]` reads child leaf outcomes).
  Upstream sessions are held by `mcp.Manager` (`internal/tools/mcp/manager.go`), which the workflow MCP mount shares;
  `--mcp --cache D` keeps read-only upstream results for `D` (off by default, typed as `mcp.ManagerConfig`).
- A native row binds only when `verified` (live-checked), its runners include the route's, and `direct_only` matches.
- When nothing fits, the plan has `applied: false` and a reason naming who can; the dispatch still runs without the
  ability. Nothing is substituted.

## The dispatch record (`subagents.Dispatch`, written by `dispatch/exec`)

One attempt at `state/dispatch/<DispatchID>.json`, events beside it: id, trace, status (`running`, `ok`, `failed`,
`canceled`, `lost`) and error kind; route, requested overlay, `RoutePlan`; budget, limit hit, usage, spend, context;
ability plans; partial output; session, workdir, PID, owner; launch receipt (env names only); serve lease
(`serve.path` is `leased` on a warm server or `cold` after a warm miss); changed files; duration; translation losses.
Credential values are never written. `owner` is the host session that started the dispatch (`CLAUDE_CODE_SESSION_ID`)
and `description` is the task's first line, scrubbed and cut to 96 characters: the two fields a view needs to place a
dispatch under its session and name it.

`claude-code agents dispatch` tries a failed dispatch once more (`exec.Supervisor.WithRetry`): on the plan's next
hop when `--fallback` planned one, else on the same route after a cooldown (5 s, six times that after a rate limit,
jittered; a login already tried in this dispatch is never hit again at once). A canceled dispatch, a budget cutoff
other than a stall, a `quota`, `usage`, `schema` or `context` failure and `--fallback none` get no second try, and
callers with their own retry loop (review, workflow stages, takeover) leave it off. The record's `plan.hops` lists
every try, `usage` sums them, `answered_usage` holds the last try alone, and `agents result` prints one `try N` line
each. A launch's proxy token names its try (`auth.SessionClaims.Try`, from `LaunchSpec.Try`), the proxy writes it on
the usage row (`meter.UsageRow.Try`), and `claude-code usage --by dispatch` lists each try's share under a dispatch
that made calls on two or more tries. A warm Pi worker shares one token across dispatches, so it names the turn's
dispatch and try in the `X-Harness-Dispatch` and `X-Harness-Try` request headers (`servers.HeaderDispatch`), which
the proxy reads when the token names no dispatch; the row's agent is then the dispatch's own (falling back to
`X-Harness-Agent-Type` when the dispatch id ends in `-leaf`). Warm `opencode serve` slots prefix their proxy
`baseURL` with `/s/<slot>` so the daemon resolves the active lease's `dispatch`, `try`, and `agent_type` per slot.

## Mods and the dispatch band (`mods/`)

`mods/` is one Claude Code plugin, `harness-mods` (`mods/.claude-plugin/plugin.json`, `mods/hooks/register.tsx`).
Each mod is written against the `Host` type of `mods/shared/host.ts` and reads only the CLI's versioned JSON;
`register.tsx` is the one file that binds `Host` to the engine, and its `MODS` list names the mods it loads:
`dispatch-spawn`, `agents-chat`, `codemode` and `slash-usage`.

- **Loading:** every Claude launch sets `CLAUDE_CODE_PLUGIN_DIRS` to `<config dir>/mods`: the `anthropic`, `claude`
  and `databricks` verbs and the `bin/claude` shim (`claude-code claude --launcher`), print runs included. A value
  the caller set is kept. A headless session (`-p`, a dispatched leaf) loads the plugin and starts no mod. A session
  started by the native binary alone has no mods: `claude-code doctor mods` warns on the session row, and
  SessionStart shows `mods not loaded: …` once.
- **Lifecycle:** a mod that throws at start is reported once as a toast `harness-mods: <mod>: <error>` and the rest
  still load. `session.end` disposes the mods only when the process stops; `clear`, `resume` and `logout` keep them,
  since no `session.start` follows. Mods read `CLAUDE_CODE_BIN`, `CLAUDE_CODE_AGENT`, `CLAUDE_CODE_PLUGIN_DIRS` and
  `CODEMODE`; a name missing
  from `envOf` in `register.tsx` reads as unset.
- **Band:** `dispatch-spawn` draws one dim row under the status line, next to the engine's own agent rows, per
  running dispatch whose record's `owner` is this session, read every 5 s from
  `claude-code agents dashboard --tree --status running --owner <session> --format json`, however the dispatch was
  started. Rows are newest first, at most 8, then `… <n> more`; a `/dispatch` spawn the tree does not list yet comes
  first, with no age. The status line gives a mod five rows at most, its own text among them, so rows past that
  fold into `… <n> more` too. Where it has no row to spare, and on a surface with no status line, the rows are drawn
  above the prompt instead. When the read fails the band shows `dispatch: could not read the tree: <reason>`. A
  dispatch shown in an engine agent's row is left out of the band.
- **Agent rows:** each active dispatch or native background Bash task an engine subagent started is appended as its
  own child row (`├ ● …` / `└ ● …`) directly beneath that subagent's native `AgentRow` (`<Box flexDirection="column">`
  wrapping `await next(e)`), keeping the native row intact; linked dispatches are omitted from the band. Dispatches
  are linked by `tool.call` (`agentId`, dispatch ids in `agents wait|result` or `--background` output, else nearest
  running record); native background Bash tasks are linked by `backgroundTaskId` (`bg: <description|cmd> <age>`) and
  cleared on `TaskStop`, `session.append` (`task-notification`), or when the subagent ends. A mod cannot add top-level
  rows to the agent list, so main-thread dispatches or ones whose subagent has ended stay in the band. When an
  `Agent` call's description lacks the served model id (auto mode leaves the input as written), the first child row
  is that id, read from `<config dir>/bin/.hookd --served-model` (the `rewrite` hook's resolver) and matched to the
  agent by type and description.
- **Message rows:** the engine's collapsed row for a subagent's hand-back (`Message from @copilot`) gains the
  subagent's last dispatch after the name: `Message from @copilot databricks-claude-sonnet-5-5: Goal: cut CPU…`
  (`Host.ui.labelMessages`, `ui.render` `UserMessage`). The label is kept after the dispatch ends: from a read that
  saw it running, or read by the id a subagent's `agents dispatch` call printed (`agents result --format json`). A
  row is matched to the sender's dispatch its body names, else to the only dispatch kept under that sender name. Two
  same-named subagents with no id in the body, and the expanded row, keep the engine's own row.
- **Row:** `● <roster agent> <served model id>: <task> <age>`, for example
  `● opencode databricks-claude-sonnet-5-5: Goal: the rewrite hook raises… 3m05s`. The roster agent and the model
  identify the row: the model is the route's `served` id (the id the provider serves it under, so the provider
  shows). The task is only a clip of the record's `description`, 32 characters, enough to tell two rows apart; the
  age since the record's `time` reads `42s`, `3m05s` or `1h02m`.
- **Agent tool labels:** the host already shows the roster agent type, so a subagent's `description` is the served
  model id and a few words (`databricks-claude-opus-5-5: proxy cooldowns`), never the agent name again or the
  whole task.

## Commands

```bash
claude-code agents abilities [--format text|json]                    # native rows per agent plus the harness row
claude-code agents dispatch [--background] [--agent A] [--provider P] [--profile P] [--model M] [--runner R]
  [--tier T] [--effort E] [--pool P] [--fallback F] [--direct] [--role R] [--session ID] [--timeout D]
  [--ability K[=V]]... [--workdir D] [--brief <file|->]... [--policy fail-fast|collect-all] [--collector D]
  [--pool-role middle|leaf] [--peer NAME] [--dry-run] [--format text|json] -- <task>
claude-code agents wait [--timeout D] [--peer NAME] <id>...
claude-code agents tail [-f] [--text-only] [--tools] <id>
claude-code agents result [--format text|json] <id>
claude-code agents cancel [--timeout D] <id>...
claude-code agents status [--reap] [--dir D] [--peer NAME] [--format text|json]
claude-code agents trace [<dispatch-id>] [--dir D] [--limit N] [--format tree|json]
claude-code agents dashboard [--tree] [--dir D] [--status S[,S]]... [--owner SESSION] [--detail] [--peer NAME]
  [--format text|json]
claude-code agents sync [--agent all|codex|copilot|gemini|opencode] [--dry-run] [--replace]  # skills, hook files
claude-code agents codemode [on|off|only|status|--exec|--mcp|--call|--store|--load]
claude-code agents migrate --discover | --from A[,B|all] --to C[,D|all] [--kind K,...] [--scope user|workspace|both]
  [--conflict skip|prefix|replace] [--plugin-name N] [--link] [--flatten-rules] [--bridge-sse] [--apply] | --rollback RUN
claude-code agents msg|claims|asks|failures                           # messages, advisory claims, owner asks, failures
```

`agents dispatch --pool-role middle|leaf` runs the dispatch as a tier of the active agent pool: the tier's route
(`opencode` on `serve` for the middle, runner `pi` on the Databricks pool at tier `fast` for a leaf) fills every route
flag the call leaves unset, and the roster's default model is not applied. With two or more `--brief` files and
`--pool-role leaf` the fan-out runs at most the leaf tier's `max_workers` leaves at once, tries a failed leaf once
more after the cooldown, and, when the tier sets `spread_profiles`, counts each running leaf against its login so
the next leaf is planned on the least loaded one. The report's `leaves` rows each carry the leaf's own `handback`.
Each leaf record carries `trace.parent`, so `agents trace <middle id>` lists a middle's leaves after a restart and
`agents result <leaf id>` prints each answer.

A dispatch counts its depth: `CLAUDE_CODE_DISPATCH_DEPTH` travels with `CLAUDE_CODE_DISPATCH_ID`, a root session's
dispatch is depth 1, and the record keeps it as `trace.depth`. A warm Pi worker sets both for the turn it runs. A
dispatch deeper than the pool's `max_depth` (3) is reported on stderr and still runs, as a leaf: its `fan_out` plan
reads `applied: false` with the reason.

`agents dashboard` is the one agents view (dispatch tree, sessions, lanes, proxy and vault, usage); `--tree` prints the
dispatch tree alone (`--status` or `--owner` imply it), and a row matching both keeps its subtree and ancestors.

`agents dispatch --mode loop --brief <file>...` sends the briefs again on their own hand-back until it carries
`done: true`, `--until <When>` holds (`round`, `status`, `done`, `summary`, `unfixed_count`, `files_count`), or
`--max-iter` rounds ran (default 3); `--loop-timeout D` bounds all rounds. The report's `loop` gives the exit
(`status.LoopExit`) and the round count. A later round or `--wave` gets the hand-back before it at the end of its
prompt. `--fanout-timeout D` is the wall clock the leaves of one fan-out share (each wave, each loop round): a leaf
still running then is canceled, and the finished ones are merged and consolidated as usual (`pattern.Options.Timeout`).

`--dry-run` prints the resolved route plan and ability plans without starting a driver. `--peer <name>` targets a paired
remote host configured via `claude-code remote devices --connect`.
