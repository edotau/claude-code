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
- **Hooks never block.** There is no `safety` module, and the reply has no `permissionDecision` field. A module
  returns one of four actions: `allow`, `rewrite`, `context`, `notify` (`internal/core/event`).
- **Telemetry:** one row per module run (elapsed ms, context bytes added, overrun, health word) in
  `state/telemetry/telemetry-YYYYMMDD.jsonl`. A failed run also keeps a `detail`: its error message with secrets
  scrubbed, on one line, at most 200 characters; `claude-code doctor hooks` prints the latest one per module.

## Modules and events

Run order is registration order in `cmd/harness-hook/wire.go`; a module runs only for the events it declares.

| # | Module | Events | Effect |
| --- | --- | --- | --- |
| 1 | `rewrite` | PreToolUse | Rewrites Bash commands through `tools/shellwrap` (`rules/rtk.md`); raises `timeout` |
| 2 | `guide` | UserPromptSubmit, PreToolUse, InstructionsLoaded | Adds matched sections; records host-loaded files |
| 3 | `remember` | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, Stop, PreCompact | Memory |
| 4 | `spawn` | SubagentStart, SubagentStop, Stop | Adds dispatch context; reports hand-back format |
| 5 | `quality` | SessionStart, PostToolUse, PostToolUseFailure, Stop | Plan backlog; lint and plan filing; format at Stop |
| 6 | `claims` | PreToolUse, PostToolUse, UserPromptSubmit | Reports file ownership overlaps and queued lanes |
| 7 | `mask` | PostToolUse, Stop | Masks secrets in tool output through `platform/redact` |

`guide` offers a section at most once per context window and never one the host loaded itself (`InstructionsLoaded`).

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

- After a write tool (`event.HookInput.IsWrite`) it reports, in at most 10 lines, `gofmt -l` for a `.go` file and the
  `mdsmith` findings for a `.md` file under a `.mdsmith.yml`. It never formats after an edit: that would change the
  file under the next `Edit`.
- The same pass reports plan filing: a draft saved under the drafts directory, a misnamed plan, an index row with no
  file, and a finished plan it moved to the archive (`plans.go`; the one module that reports on a file after an edit).
- At `Stop` (deadline 10 s, formatters end 3 s earlier) it claims each row by renaming it to `.taken-<pid>`, runs
  `gofmt -w` or `mdsmith fix` once per path that still exists, removes the settled rows and names the files whose
  bytes changed in a `systemMessage`. A file the session did not write is not touched; a row the deadline cut off or
  whose file cannot be read goes back for the next `Stop`, and a formatter's own failure is shown once. A claim older
  than 60 s is adopted, with the row written since; a row that cannot be decoded stays and is reported; an old
  `<session>.files` list is moved in. Each file is formatted under a non-waiting lock on the file itself
  (`fsx.TryLock`), so two `Stop`s never format one file at once: the one that finds it locked leaves the row.
- At `SessionStart` it archives every plan whose tasks are all ticked (`plan.ArchiveCompleted`) and reports the
  backlog (`plan.Backlog`): open tasks and active plans as a `systemMessage`, and the five oldest plans with their
  next open task as context, with the `plan tick` forms that close a task. It reports and never holds a session.
- On `PostToolUseFailure` of a Bash call whose error starts `Exit code 1` and whose last stage is `grep`, `rg` or
  `git grep`, it adds the note that exit 1 means no match.
- A missing `gofmt` or `mdsmith` is reported once per session and changes nothing.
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
