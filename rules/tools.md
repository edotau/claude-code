---
scope: global
---

# Tools: Shell Output, Code Search, Hooks and Jev

## Shell output (`rtk`)

Model-facing shell commands run in their compact `rtk` form; the `rewrite` hook and the `bin/.rtkwrap` PATH shim
(`cmd/rtkwrap`, `internal/tools/shellwrap`) apply it.

- **Shim activation and fallback:** `bin/.rtkwrap` rewrites a shimmed tool whenever stdout is captured by a pipe or
  socket (even without a shell pipeline) and the parent is an agent host or its tool shell (including Pi-shell
  commands); if `rtk` is missing or fails to start, it falls back to running the real binary outside the shim
  directory.
- **Shimmed tools:** `git`, `gh`, `go`, `grep`, `rg`, `find`, `ls`, `tree`, `diff`, `make`, `docker`, `kubectl`, `oc`,
  `curl`, `wc`, `ps`, `du`, `df`, `stat`, `jq`, `ssh`, `golangci-lint`.
- **Rule table:** YAML rules (`internal/assets/shell/rules/*.yaml`) and word sets (`internal/assets/shell/words.json`,
  `shell-words` v1) compile through `internal/tools/shellwrap/rulegen` into `table_gen.go`, so the shim starts in
  `< 5 ms` with no YAML parsing on the hot path.
- **Evaluation order (`shellwrap.Decide`):** per command segment, `keep` rules first (first match wins, `any`-tool
  rules before tool-specific ones), then `rewrite` (first match wins), then `wrap` (**last** match wins, keeping
  `rtk`'s table precedence); `advise` notes collect independently. One kept segment runs the whole line raw.
- **Uncut by rule** (`verdict: raw`, `action: keep`), so matching lines, exact bytes and test failures are never
  summarized:
  - pattern search (`rg`, `grep` when piped or selecting exact lines, `git grep`, `rtk bypass <cmd>`);
  - machine-readable flags (`--json`, `--format`, `--porcelain`, `-z`, `--null`, `-o json|yaml`);
  - git value subcommands (`rev-parse`, `symbolic-ref`, `merge-base`, `ls-files`, `for-each-ref`, `cat-file`,
    `hash-object`, `write-tree`, `commit-tree`, `update-ref`, `patch-id`, `config`);
  - file-output flags (`--output`, `-o`), `git commit`, branch mutations (`git branch -d|-D|-m|-M`) and linked-worktree
    checks;
  - `go test` in every form (`go.test-raw`, owner 2026-12-10: rtk's summary once reported all passed while a package
    failed past its 10 MiB input limit); `go build` stays compacted (`go.compact`).
- **Decision log:** each shim call appends a `shellwrap.Decision` (`shell-decisions` v2) to
  `state/rtkwrap/decisions.jsonl` with `surface`, `tool`, `verdict`, `reason`, `rule`, `cwd`, `flags`, `argc` and
  `pid`, never flag values.
- **Truncated output:** when `rtk` prints `[full output: rtk recall <hash>]`, read it with `rtk recall <hash>` or run
  `rtk bypass <cmd>` rather than re-running the wrapped command.
- **Single files:** use `Read`, not `cat` or `head`.
- **Shell (`bash` / `sh` only):** harness shell execution standardizes on `bash` or POSIX `sh` (never `zsh`); in hosts
  whose built-in command tool defaults to `zsh`, wrap commands in `bash -c '...'` / `sh -c '...'` or use MCP
  `run_script` / `ctx_execute` (`language: "bash"` or `"sh"`).
- **Code mode** (`CODEMODE=on|only`, `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `OPENCODE_FLAGS=full_codemode`, or a
  `state/rtkwrap/sessions/<session>` file, `shell-codemode` v1) turns wrapping off for the session (`verdict: raw`,
  `reason: codemode`) and strips typed `rtk <tool>` / `rtk bypass` prefixes (`verdict: stripped`), so scripts receive
  exact stdout.

## Code search

- **One-shot search & slicing:** `claude-code graph slice --grep <pattern> [path...]` or
  `claude-code graph slice <file:line|file#sym|sym>...` extracts complete enclosing Go/Python/TS declarations plus
  direct callers in one call. Batch independent `Read` calls in parallel in the same turn instead of sequential
  25–30 line windows.
- **Symbols and call graph:** `claude-code graph symbol <name>`, `graph callers|callees <sym>`,
  `graph dependents <pkg>` and `graph impact <target>` (`rules/memory-graph.md`).
- **Text:** `rtk rg -n <pattern>` or `git grep -n <pattern>` across tracked files.

## In-session concurrency & code mode (`run_goroutines`, `run_script`)

Served across every agent via the `harness` MCP server (`claude-code agents codemode --mcp`) and Pi's warm pool:

- **Barrier-free single-agent DAG (`run_goroutines`):** when a turn needs 2+ independent `slice` queries, shell/Python
  scripts, or MCP `call` steps, batch them in one `run_goroutines` call (`key`, optional `after`/`owns`, `read_only:
  true`, upstream outputs in `CODEMODE_DEPS`). Tasks run concurrently in Go goroutines (~30–300 ms) with zero subagent
  cold-start or prompt re-send.
- **Single-pass raw scripting (`run_script`):** use `bash`, `sh`, `python`, `javascript`, or `go` to join or filter
  SQLite, JSON, or multi-file state in one turn (`CODEMODE=on`, raw output without `rtk` truncation). Pass
  `read_only: true` on inspection scripts to skip the post-run worktree mtime walk; omit it on scripted edits to get
  automatic formatting and lint feedback.
- **Deterministic ops tools (`verify_changes`, `fleet_sync`, `worktree_lane`):** invoke one-call parallel readiness
  checks (`review verify`), tailnet fleet status/rollout (`remote sync`), and worktree lane CRUD/gate/land/sweep
  (`worktree create` auto-warms a Pi worker in the new directory); in Claude Code TUI mods, `/verify-changes`, `/caps`,
  `/fleet`, `/lane`, `/dbx`, and `@slice:<sym>` / `@impact:<target>` submit expansion run the same verbs directly.

## Off-context indexing & search (`ctx_search`, `ctx_execute`, `ctx_batch`)

Served across every agent via the `harness` MCP server (`claude-code agents codemode --mcp`), the Pi `codemode` mod,
and `claude-code agents ctx` (`internal/tools/ctxstore`, `<StateDir>/ctxstore/context.db`). Store, retention and
settings: [docs/reference/ctxstore.md](../docs/reference/ctxstore.md).

- **Logs, large configs, URLs & spilled outputs (`ctx_search`):** queries local external-content SQLite FTS5 using
  Porter BM25 + Trigram Reciprocal Rank Fusion (RRF) over format-aware chunks (Go AST, brace/indent code, Markdown
  breadcrumbs, JSON/YAML/TOML, diffs, stack-trace-grouped logs). Pass `paths` (files, directories, or URLs) for
  Just-In-Time incremental indexing; pass `reverse: true` for tail-first log inspection.
- **Bounded script extraction (`ctx_execute`):** runs `bash`, `sh`, `python`, `javascript`, or `go` to filter massive
  logs or JSON payloads; full scrubbed output is indexed into `ctx_search` and only a compact head+diagnostics+tail
  preview (default 4 KiB) enters context.
- **Parallel batch commands (`ctx_batch`):** runs multiple shell commands concurrently, indexes combined outputs, and
  filters directly by `queries` in a single tool turn.

## Decisions (`jev`)

Jev (`/v1/systemone`, `internal/platform/jev`) answers `choice`, `score` and `noul` questions with calibrated
probabilities; it advises and routes and never blocks. The eight enforceable rules, thresholds and formulas:
[docs/reference/system-one.md](../docs/reference/system-one.md).

- Every question contract and threshold lives in `internal/assets/decisions/defaults.json`, loaded through
  `jev.LoadRegistry`; no question string or threshold number sits at a call site.
- Fail open (R40): a nil client, an error or a timeout falls back to deterministic Go. Endpoints are loopback only,
  and `jev.Client` is wired through explicit constructors, never from an environment variable.

## Hooks (`.hookd`)

### Authoring a module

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

### Modules and events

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

### Runtime contract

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
