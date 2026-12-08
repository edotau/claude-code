---
scope: harness
paths:
  - "cmd/harness-hook/**"
  - "internal/hooks/**"
  - "internal/core/event/**"
---

# Hooks (`.hookd`)

One hook binary, `.hookd` (`cmd/harness-hook`), runs every hook module for one agent hook event. Design:
`plans/claude-code/archive/2026-12-04-schema-memory-hooks.md`.

## Contract

- **Invocation:** `.hookd <Event>` with the agent's hook payload as JSON on stdin.
- **Listing:** `.hookd --events` prints every event some module declares, one per line: today `SessionStart`,
  `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `PostToolUseFailure`, `SubagentStart`, `SubagentStop`,
  `PreCompact`, `Stop`, `InstructionsLoaded`.
- **Registration:** `claude-code install` seeds a new `settings.json` with one `.hookd <Event>` entry per listed
  event; in an existing one it adds the entries that are missing and removes `.hookd` entries for events no module
  declares, after a backup (`rules/settings-management.md`).
- **Catalog:** `.hookd --describe` prints `event.HookCatalog` (`schema` 1): per event, the modules in run order and
  `budget_ms`, the sum of their deadlines.
- **Health:** `claude-code doctor hooks` runs three checks on top of the binary and stamp rows. `hook-wiring`
  (`event.HookCatalog.Wiring`) compares `settings.json` with the catalog: a declared event with no entry (`missing`), an
  entry that passes another event's name than its key (`mismatch`), an event no module declares (`undeclared`), an
  invalid `matcher`, and a `timeout` below `budget_ms`. `hook-probe` runs `.hookd` once per declared event on an empty
  config directory and checks exit 0, one JSON document and no `.hookd:` line on stderr, after a malformed payload as
  the control. `hook-errors` lists the module errors recorded since the installed binary was built.
- **At SessionStart** `.hookd` itself adds a `systemMessage` naming the wiring findings and the module errors of the
  last 24 h since its build, so a missing entry or a failing module shows in the next session, not days later.
- **Always exits 0.** A malformed payload, a module error, a panic or a module past its deadline (500 ms each,
  `engine.DefaultTimeout`, or the module's own `Budget(event)` when above zero) is skipped, written to stderr as
  `.hookd: hook <module>: <error>` and recorded in telemetry; the remaining modules still run.
- **One JSON document on stdout**, written once at the end. A run with no effect prints `{}`.
- **Hooks never block.** There is no `safety` module, and no module can set a decision: the one `permissionDecision`
  ever written is `allow`, beside a rewrite in codex's dialect, which needs it. A module returns one of four actions:
  `allow`, `rewrite`, `context`, `notify` (`internal/core/event`).
- **Telemetry:** one row per module run (elapsed ms, context bytes added, overrun, health word) in
  `state/telemetry/telemetry-YYYYMMDD.jsonl`. A failed run also keeps a `detail`: its error message with secrets
  scrubbed, on one line, at most 200 characters; `claude-code doctor hooks` prints the latest one per module.

## Other agents' hook files

`claude-code agents sync [--agent all|codex|copilot|gemini|opencode]` writes each agent's own hook file so its
interactive CLI runs `.hookd` too; `claude-code install` runs the same sync (`install.SyncAgentHooks`) for every agent
whose config directory exists. Each entry sets `HARNESS_HOOK_AGENT=<agent>`, which picks the reply dialect
(`engine.RenderFor`).

| Agent | File | Sync owns | Events | Reply the agent uses |
| --- | --- | --- | --- | --- |
| codex | `~/.codex/hooks.json` | handlers that run `.hookd`; other handlers stay | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, SubagentStop, PreCompact, Stop | Claude's document; a rewrite adds `permissionDecision: "allow"`, no `updatedToolOutput` |
| copilot | `~/.copilot/hooks/claude-code-harness.json` | the whole file | codex's plus PostToolUseFailure; PascalCase keys, so copilot sends Claude's payload | `additionalContext` |
| gemini | `~/.gemini/config/hooks.json` | the `claude-code` key | SessionStart, PreToolUse, PostToolUse, Stop | Antigravity's |
| opencode | `~/.config/opencode/plugins/claude-code-harness.js` | the whole file (`internal/assets/opencode/harness.js`) | a session's first prompt as SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure, Stop | `updatedInput` only |

- An event is written only when `.hookd --events` lists it. A file that changes is first copied to
  `state/backups/settings/`; a current file is not written and reads `unchanged`.
- codex skips a new or changed hook until it is trusted. Launches through the harness (`claude-code codex`, a codex
  dispatch) pass `--dangerously-bypass-hook-trust`, which runs every enabled hook without that review (owner ruling,
  2026-12-08); a bare `codex` needs one visit to `/hooks` after a sync changes the file.
- `claude-code doctor agent-hooks` (part of `doctor hooks`) reports each file as current or out of date and names the
  sync command; it writes nothing.

## Modules and events

Run order is registration order in `cmd/harness-hook/wire.go`; a module runs only for the events it declares.

| # | Module | Events | Effect |
| --- | --- | --- | --- |
| 1 | `rewrite` | PreToolUse | Rewrites Bash commands through `tools/shellwrap` (`rules/rtk.md`); raises `timeout` |
| 2 | `guide` | UserPromptSubmit, PreToolUse, InstructionsLoaded, SubagentStart | Adds matched sections; records host-loaded files |
| 3 | `remember` | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, Stop, PreCompact | Memory |
| 4 | `spawn` | SubagentStart, SubagentStop, Stop | Adds dispatch context; reports hand-back format |
| 5 | `quality` | SessionStart, PostToolUse, PostToolUseFailure, Stop | Plan backlog; immediate format+lint on edit; Stop fallback |
| 6 | `claims` | PreToolUse, PostToolUse, UserPromptSubmit | Reports file ownership overlaps and queued lanes |
| 7 | `mask` | PostToolUse, Stop | Masks secrets in tool output through `platform/redact` |

`guide` offers a section at most once per context window (the session, or one subagent in it) and never one the host
loaded itself (`InstructionsLoaded`). The first prompt that is given a block recalls in full; a later prompt keeps
path and trigger matches and drops word-only matches scoring under 5, unless a Jev client judges the hits. A worker
subagent gets one recall on its brief at `SubagentStart`; the vendor wrappers and `Explore` get none.

`remember` injects the memory index and recall, reindexes, captures and meditates (`rules/persistent-memory.md`).
On `PreCompact` it also writes `memory/handoffs/<date>-session-<id8>.md` (first prompt, edited files, the session's
commits, branch state, latest prompt) and appends a row to `state/memory/compactions.jsonl`; the next `SessionStart` of
that session names the file. After a write under `memory/reports/` it names the report sections the file lacks
(`memo.Report.MissingIn`) as a notice. At `SubagentStart`, `spawn` shows the leaf the hand-back JSON shape,
marshalled from `subagents.Handback`, and names the brief fields a prompt of 40 characters or more lacks
(`subagents.BriefText.Brief().Missing`: goal, owns or read-only, done check) as context. At `SubagentStop` it checks
the hand-back's footer and JSON object, reading the payload's `last_assistant_message` or, when the report went
through the `SubagentHandback` tool, the subagent's own transcript (`agent_transcript_path`); that event has no
context channel, so its advisory is shown as a `systemMessage`.

`rewrite` also sets the Bash `timeout` for a foreground `claude-code agents dispatch|wait --timeout D` call to
`min(sum of D + 10 s, 10 min)` when the call's own value is lower. A background call is left alone; under
`permission_mode: auto` the input is not changed and the value is given as context. Under that mode the command
rewrite is likewise given as context only, because an input change voids auto mode's review of the call.

`quality` (`internal/hooks/quality`) keeps the files a session wrote in `state/quality/<session>.q/`, one row file
per path, named by a hash of the path (`{"schema":1,"path":...}`, written whole, so a later edit replaces it):

- After a write tool (`event.HookInput.IsWrite`) it runs `analyze.PolishFiles` (1.5 s budget): built-in formatting for
  `.go` (`go/format`) and `.md` (`mdsmith` under `.mdsmith.yml`), plus opportunistic formatting when installed for
  `.py` (`ruff`/`black`), `.sh`/`.bash` (`shfmt`), `.rs` (`rustfmt`), and config-gated `.ts`/`.js`/`.css`/`.html`
  (`biome`/`prettier`) and `.toml` (`taplo`). It then reports up to 10 repo lint findings (Go quality caps, `bash -n`,
  `json.Valid`, `mdsmith`, `ruff`). Any file locked or past the 1.5 s budget is queued in `state/quality/<session>.q/`.
- The same pass reports plan filing: a draft saved under the drafts directory, a misnamed plan, an index row with no
  file, and a finished plan it moved to the archive (`plans.go`; the one module that reports on a file after an edit).
- At `Stop` (deadline 10 s, formatters end 3 s earlier) it claims any queued rows by renaming each to `.taken-<pid>`,
  runs `analyze.FormatFiles` once per existing path, removes settled rows, and reports changed files in a
  `systemMessage`. Locked or deadline-cut rows stay queued for the next `Stop`; stale claims (> 60 s) are adopted.
- At `SessionStart` it archives every plan whose tasks are all ticked (`plan.ArchiveCompleted`) and reports the
  backlog (`plan.Backlog`): open tasks and active plans as a `systemMessage`, and the five oldest plans with their
  next open task as context, with the `plan tick` forms that close a task. It reports and never holds a session.
- On `PostToolUseFailure` of a Bash call whose error starts `Exit code 1` and whose last stage is `grep`, `rg` or
  `git grep`, it adds the note that exit 1 means no match.
- Missing external formatters/linters are silent no-ops (`mdsmith` absence is reported once per session).
- A note in the memory bank is neither linted nor formatted: it uses wikilinks and `remember` keeps it.

## How results combine (`internal/hooks/engine`)

- Each module sees the tool input as rewritten by the modules before it; on a shared key the later module wins.
- Context text from all modules shares one 8192-byte budget (`DefaultPromptBudgetBytes`); earlier modules keep their
  bytes and later text is cut on a rune boundary.
- `updatedInput` is emitted only on PreToolUse, `updatedToolOutput` only on PostToolUse, and `hookSpecificOutput` only
  for SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure and SubagentStart.

## Authoring a module

1. First read the module table above and extend the module that already owns the event or concern
   (`rules/principles.md` → Extend before adding). Only when none fits, create one package `internal/hooks/<name>`
   with `New(Options) event.HookHandler`; implement `Name()`, `Events()` and
   `Handle(ctx, in) (event.HookDecision, error)`.
2. Return `event.ActionAllow` with no effect when the event does not concern the module; honour `ctx` cancellation.
   Read the payload through `event.HookInput`'s typed fields (`Error`, `PermissionMode`, `AgentID`,
   `AgentTranscriptPath`, `LastAssistantMessage`, `Trigger`, the tool fields); a field a module needs is added to
   `HookInput` and its decoder, never parsed from `Raw` inside the module (`rules/principles.md` → Schemas first).
3. Register it explicitly in `defaultHandlers` in `cmd/harness-hook/wire.go` at the position it must run; no
   blank-import registration.
4. Report problems as context or `systemMessage`; never add a deny, ask, block or wait (`rules/principles.md`).
5. Verify with `go build ./...`, `go vet ./...`, `.hookd --events` and a live run:

```bash
go build -o bin/.hookd ./cmd/harness-hook
bin/.hookd --events
printf '%s' '{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"git status"}}' \
  | bin/.hookd PreToolUse
```
