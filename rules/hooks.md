---
scope: harness
paths:
  - "cmd/hookd/**"
  - "internal/hooks/**"
  - "internal/core/event/**"
---

# Hooks (`.hookd`)

## Authoring a module

Steps to add, change or remove a hook module. What each module does, the other agents' hook files, health checks
and telemetry: [docs/reference/hooks.md](../docs/reference/hooks.md).

**Add or change**

1. Extend the module in the table below that owns the event or concern (`rules/principles.md` → Extend before
   adding). Only when none fits, create `internal/hooks/<name>` with `New(Options) event.HookHandler` (`Name()`,
   `Events()`, `Handle(ctx, in) (event.HookDecision, error)`).
2. Return `event.ActionAllow` when the event does not concern the module; honour `ctx` cancellation.
3. Read the payload through `event.HookInput`'s typed fields; add a missing field there, never parse `Raw`.
4. Register the constructor in `cmd/hookd/wire.go` in run order: `defaultHandlers` and each `handlersForEvent` case.
5. Report as context or `systemMessage`; never add a deny, ask, block or wait.
6. Update the table row and the module's section in `docs/reference/hooks.md` in the same commit.

**Remove**

1. `claude-code graph dependents internal/hooks/<name>`; move what another module still needs.
2. Delete its constructor from `defaultHandlers` and every `handlersForEvent` case, then the package.
3. Delete its table row and reference section; repoint links (`rtk rg -n 'hooks/<name>'`).

**Verify (both)**

```bash
go build ./... && go vet ./... && go build -o bin/.hookd ./cmd/hookd
bin/.hookd --describe      # per event: modules in run order and budget_ms
make install               # settings entries follow `.hookd --events`; syncs the other agents' hook files
claude-code doctor hooks   # hook-wiring, hook-probe, hook-errors
```

## Modules and events

Run order is registration order in `cmd/hookd/wire.go`; a module runs only for the events it declares.

| # | Module | Events | Effect |
| --- | --- | --- | --- |
| 1 | `rewrite` | PreToolUse | Rewrites Bash commands through `tools/shellwrap` (`rules/tools.md`); raises `timeout`; prefixes `Agent` `description` with served model id |
| 2 | `guide` | UserPromptSubmit, PreToolUse, InstructionsLoaded, SubagentStart | Adds matched sections; records host-loaded files and core set at window start |
| 3 | `remember` | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, Stop, PreCompact, SessionEnd | Memory; handoffs |
| 4 | `spawn` | SubagentStart, SubagentStop, Stop, SessionEnd | Adds dispatch context; reports hand-back format; lists live background shells at Stop, stops them at SessionEnd |
| 5 | `quality` | SessionStart, PostToolUse, PostToolUseFailure, Stop | Plan backlog; immediate format+lint on edit; Stop fallback |
| 6 | `claims` | PreToolUse, PostToolUse, UserPromptSubmit | Reports file ownership overlaps and queued lanes |
| 7 | `mask` | PostToolUse, Stop | Masks secrets in tool output (`platform/redact`); trims oversized Bash help output |

Each module has one section in `docs/reference/hooks.md` (`## <name> module`).

## Runtime contract

- `.hookd <Event>` reads the agent's hook payload as JSON on stdin and writes one JSON document on stdout (`{}` when
  nothing applies). It always exits 0: a malformed payload, a module error, a panic or a module past its deadline
  (500 ms, or the module's own `Budget(event)`) is skipped, logged to stderr and telemetry, and the rest still run.
- No new restriction hooks. A module returns `allow`, `rewrite`, `context` or `notify` (`internal/core/event`) and
  cannot decide; the one verdict comes from the `scan` gate, which the engine asks first on `PreToolUse` and which
  is not a module (`docs/reference/scan.md`).
- Each module sees the tool input as rewritten by the modules before it. Context from all modules shares one
  8192-byte budget per event; earlier modules keep their bytes.
- `claude-code install` writes one `.hookd <Event>` settings entry per event in `.hookd --events`, and
  `claude-code agents sync` writes the same into codex, copilot, gemini and opencode's own hook files.
