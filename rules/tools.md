---
scope: global
---

# Tools: Shell Output, Code Search and Jev

## Shell output (`rtk`)

Model-facing shell commands run in their compact `rtk` form; the `rewrite` hook and the `bin/.rtkwrap` PATH shim
apply it. Rule table, evaluation order, shimmed tools and the decision log:
[docs/reference/rtk.md](../docs/reference/rtk.md).

- **Shim activation and fallback:** `bin/.rtkwrap` rewrites a shimmed tool whenever stdout is captured by a pipe or
  socket (even without a shell pipeline) and the parent is an agent host or its tool shell (including Pi-shell
  commands); if `rtk` is missing or fails to start, it falls back to running the real binary outside the shim
  directory.
- **Uncut by rule:** pattern search (`rg`, `grep`, `git grep`), machine-readable flags (`--json`, `--format`,
  `--porcelain`, `-z`, `-o json|yaml`), git value subcommands (`rev-parse`, `ls-files`, `config`, ...), file-output
  flags, commits and `go test` (owner, 2026-12-10) run raw, so matching lines, exact bytes and test failures are never
  summarized.
- **Truncated output:** when `rtk` prints `[full output: rtk recall <hash>]`, read it with `rtk recall <hash>` or run
  `rtk bypass <cmd>` rather than re-running the wrapped command.
- **Single files:** use `Read`, not `cat` or `head`.
- **Shell (`bash` / `sh` only):** harness shell execution standardizes on `bash` or POSIX `sh` (never `zsh`); in hosts
  whose built-in command tool defaults to `zsh`, wrap commands in `bash -c '...'` / `sh -c '...'` or use MCP
  `run_script` / `ctx_execute` (`language: "bash"` or `"sh"`).
- **Code mode** (`CODEMODE=on|only`, `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `OPENCODE_FLAGS=full_codemode`) turns
  wrapping off for the session and strips typed `rtk` prefixes, so scripts receive exact stdout.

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
  (`worktree create` auto-warms a Pi worker in the new directory); in Claude Code TUI mods, `/verify`, `/caps`,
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
