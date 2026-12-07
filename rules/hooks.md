---
scope: harness
paths:
  - "cmd/harness-hook/**"
  - "internal/hooks/**"
  - "internal/core/event/**"
---

# Hooks (`.hookd`)

One hook binary, `.hookd` (`cmd/harness-hook`), runs every hook module for one agent hook event. Design:
`plans/claude-code/2026-12-04-schema-memory-hooks.md`.

## Contract

- **Invocation:** `.hookd <Event>` with the agent's hook payload as JSON on stdin.
- **Listing:** `.hookd --events` prints every event some module declares, one per line: today `SessionStart`,
  `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `SubagentStart`, `SubagentStop`, `PreCompact`, `Stop`.
- **Registration:** `claude-code install` seeds a new `settings.json` with one `.hookd <Event>` entry per listed
  event; an existing `settings.json` is never rewritten, so add new events there by hand
  (`rules/settings-management.md`).
- **Always exits 0.** A malformed payload, a module error, a panic or a module past its deadline (500 ms each,
  `engine.DefaultTimeout`) is skipped, written to stderr as `.hookd: hook <module>: <error>` and recorded in
  telemetry; the remaining modules still run.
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
| 1 | `rewrite` | PreToolUse | Rewrites Bash commands through `tools/shellwrap` (`rules/rtk.md`) |
| 2 | `guide` | UserPromptSubmit, PreToolUse | Adds matched instruction sections from `tools/instruction` |
| 3 | `remember` | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, Stop, PreCompact | Memory |
| 4 | `spawn` | SubagentStart, SubagentStop, Stop | Adds dispatch context; reports hand-back format |
| 5 | `filing` | PostToolUse | Reports plan naming and index findings after Write or Edit |
| 6 | `claims` | PreToolUse, PostToolUse, UserPromptSubmit | Reports file ownership overlaps and queued lanes |
| 7 | `mask` | PostToolUse, Stop | Masks secrets in tool output through `platform/redact` |

`remember` injects the memory index and recall, reindexes, captures and meditates (`rules/persistent-memory.md`).
On `PreCompact` it also writes `memory/handoffs/<date>-session-<id8>.md` (first prompt, edited files, the session's
commits, branch state, latest prompt) and appends a row to `state/memory/compactions.jsonl`; the next `SessionStart` of
that session names the file. At `SubagentStart`, `spawn` shows the leaf the hand-back JSON shape, marshalled from
`subagents.Handback`. At `SubagentStop` it checks the hand-back's footer and JSON object, reading the payload's
`last_assistant_message` or, when the report went through the `SubagentHandback` tool, the subagent's own transcript
(`agent_transcript_path`); that event has no context channel, so its advisory is shown as a `systemMessage`.

## How results combine (`internal/hooks/engine`)

- Each module sees the tool input as rewritten by the modules before it; on a shared key the later module wins.
- Context text from all modules shares one 8192-byte budget (`DefaultPromptBudgetBytes`); earlier modules keep their
  bytes and later text is cut on a rune boundary.
- `updatedInput` is emitted only on PreToolUse, `updatedToolOutput` only on PostToolUse, and `hookSpecificOutput` only
  for SessionStart, UserPromptSubmit, PreToolUse, PostToolUse and SubagentStart.

## Authoring a module

1. Create one package `internal/hooks/<name>` with `New(Options) event.HookHandler`; implement `Name()`, `Events()`
   and `Handle(ctx, in) (event.HookDecision, error)`.
2. Return `event.ActionAllow` with no effect when the event does not concern the module; honour `ctx` cancellation.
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
