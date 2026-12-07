---
scope: harness
paths:
  - "internal/core/subagents/**"
  - "internal/driver/**"
  - "internal/dispatch/**"
  - "agents/**"
  - "mods/**"
  - "internal/cli/agents.go"
---

# Agents, Runners, and Drivers

How the harness starts work on a vendor CLI. Design: `plans/claude-code/2026-12-04-schema-drivers-runtime.md`.

## Vocabulary

- **Agent:** one of five vendor CLIs, `claude`, `codex`, `copilot`, `gemini`, `opencode` (`route.AgentID`).
- **Runner:** how an agent is executed: `cli`, `pi`, `serve`, `sdk`, `http` (`route.Runner`; `auto` is request-only).
- **`pi` is a runner, never an agent.** A Pi driver is built for one agent and reports that agent.
- `coworker` is retired: no agent, runner or driver carries the name.
- `agents/*.md` is the subagent roster: `claude.md` is the general-purpose in-context worker, `Plan.md` overrides the
  host's built-in `Plan` agent, and `codex.md`, `copilot.md`, `gemini.md`, `opencode.md` are thin vendor wrappers.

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
| `driver/opencode` | opencode | `serve`, `cli` | Warm `opencode serve` pool with leased sessions; `opencode run` |
| `driver/pi` | any agent | `pi` | Pi coding agent over RPC |
| `dispatch/exec` (`NewHTTP`) | any agent | `http` | One streaming request to the loopback proxy; no vendor CLI |

`driver/registry.New(drivers...)` indexes drivers by agent and runner; two drivers for one pair is an error. It
imports no driver package: the caller builds each driver with its constructor and passes it in.

## Abilities and `Bind`

Abilities: `fan_out`, `code_mode`, `code_only`. `Registry.Bind(ability, via, route)` decides who implements one:

- `via` empty or `harness`: the harness's own implementation (the default). `fan_out` fits any route;
  `code_mode` and `code_only` need runner `pi`.
- `native`: the route agent's own row; a named agent id: that agent's row.
- A native row binds only when `verified` (live-checked), its runners include the route's, and `direct_only` matches.
- When nothing fits, the plan has `applied: false` and a reason naming who can; the dispatch still runs without the
  ability. Nothing is substituted.

## The dispatch record (`subagents.Dispatch`, written by `dispatch/exec`)

One attempt at `state/dispatch/<DispatchID>.json`, events beside it: id, trace, status (`running`, `ok`, `failed`,
`canceled`, `lost`) and error kind; route, requested overlay, `RoutePlan`; budget, limit hit, usage, spend, context;
ability plans; partial output; session, workdir, PID, owner; launch receipt (env names only); serve lease; changed
files; duration; translation losses. Credential values are never written. `owner` is the host session that started
the dispatch (`CLAUDE_CODE_SESSION_ID`) and `description` is the task's first line, scrubbed and cut to 96 characters:
the two fields a view needs to place a dispatch under its session and name it.

## Mods and the dispatch band (`mods/`)

`mods/` is one Claude Code plugin, `harness-mods` (`mods/.claude-plugin/plugin.json`, `mods/hooks/register.tsx`).
Each mod is written against the `Host` type of `mods/shared/host.ts` and reads only the CLI's versioned JSON;
`register.tsx` is the one file that binds `Host` to the engine, and its `MODS` list names the mods it loads
(`dispatch-spawn` today; a mod joins the list once it is checked live).

- **Loading:** `claude-code claude --launcher` (the `bin/claude` shim) sets `CLAUDE_CODE_PLUGIN_DIRS` to
  `<config dir>/mods` for an interactive session. A value the caller set is kept, and `-p`/`--print` runs get none;
  a headless session that loads the plugin anyway starts no mod.
- **Band:** `dispatch-spawn` draws one row above the prompt per running dispatch whose record's `owner` is this
  session, read from `claude-code agents tree --format json` every 5 s, however the dispatch was started.
- **Label:** `<roster agent> <served model id>: <task>`, for example
  `opencode databricks-claude-sonnet-5-5: Goal: the rewrite hook ...`. The model is the route's `served` id (the id the
  provider serves it under, so the provider shows), and the task is the record's `description`.

## Commands

```bash
claude-code agents abilities [--format text|json]                    # native rows per agent plus the harness row
claude-code agents dispatch [--background] [--agent A] [--provider P] [--profile P] [--model M] [--runner R]
  [--tier T] [--effort E] [--pool P] [--fallback F] [--direct] [--role R] [--session ID] [--timeout D]
  [--ability K[=V]]... [--workdir D] [--peer NAME] [--dry-run] [--format text|json] -- <task>
claude-code agents wait [--timeout D] [--peer NAME] <id>...
claude-code agents tail [-f] [--text-only] [--tools] <id>
claude-code agents result [--format text|json] <id>
claude-code agents cancel [--timeout D] <id>...
claude-code agents status [--reap] [--dir D] [--peer NAME] [--format text|json]
claude-code agents tree [--dir D] [--peer NAME] [--format text|json]
claude-code agents trace [<dispatch-id>] [--dir D] [--limit N] [--format tree|json]
claude-code agents dashboard|sync|codemode
claude-code agents msg|claims|asks|failures                           # messages, advisory claims, owner asks, failures
```

`--dry-run` prints the resolved route plan and ability plans without starting a driver. `--peer <name>` targets a paired
remote host configured via `claude-code remote devices --connect`.
