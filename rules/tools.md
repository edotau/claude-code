---
scope: global
---

# Tools: Shell Output, Code Search and Jev

## Shell output (`rtk`)

Model-facing shell commands run in their compact `rtk` form; the `rewrite` hook and the `bin/.rtkwrap` PATH shim
(`cmd/rtkwrap`, `internal/tools/shellwrap`) apply it.

- **Claude Code never changes a reviewed call (owner, 2026-12-15):** auto mode gives no verdict on a Bash call whose input
  changed after its review, nor on the other calls sent with it, in any repository, and no allow rule covers that. So
  `.hookd --compact-command`, which `mods/codemode` asks at `tool.call`, prints nothing unless
  `CLAUDE_CODE_RTK_REWRITE=on`; the command runs as sent and the PATH shim below still shortens its output.
- **Shim activation and fallback:** `bin/.rtkwrap` rewrites a shimmed tool whenever stdout is captured by a pipe or
  socket (even without a shell pipeline) and the parent is an agent host or its tool shell (including Pi-shell
  commands); if `rtk` is missing or fails to start, it falls back to running the real binary outside the shim
  directory.
- **Shimmed tools:** `git`, `gh`, `go`, `grep`, `rg`, `find`, `ls`, `tree`, `diff`, `make`, `docker`, `kubectl`, `wc`,
  `ps`, `du`, `df`, `stat`, `jq`, `ssh`, `golangci-lint` (`shellwrap.ShimTools`). `curl` runs raw: rtk's history showed
  a 9% hit rate and agents recalling 60% of what it cut.
- **Rule table:** YAML rules (`internal/tools/shellwrap/ruledata/*.yaml`) compile through
  `internal/tools/shellwrap/rulegen` into `table_gen.go`, so the shim starts in `< 5 ms` with no YAML parsing on the
  hot path. `internal/hooks/rewrite` `TestCompactCommandPinsRtkContract` pins the form of each command class below, and
  `TestRtkContractCoversEveryShimmedTool` fails when a shimmed tool has no pinned row.
- **Evaluation order (`shellwrap.Decide`):** per command segment, `keep` rules first (first match wins, `any`-tool
  rules before tool-specific ones), then `rewrite` (first match wins), then `wrap` (**last** match wins, keeping
  `rtk`'s table precedence); `advise` notes collect independently. One kept segment runs the whole line raw.
- **Uncut by rule** (`verdict: raw`, `action: keep`), so matching lines, exact bytes and test failures are never
  summarized:
  - numbered pattern search (`rg -n`, `grep -n`), `git grep` and `rtk bypass <cmd>`; plain `rg` and `grep` are
    compacted;
  - machine-readable flags (`--json`, `--format`, `--porcelain`, `-z`, `--null`; `-o json` is not one);
  - git value subcommands (`rev-parse`, `symbolic-ref`, `merge-base`, `ls-files`, `for-each-ref`, `cat-file`,
    `hash-object`, `write-tree`, `commit-tree`, `update-ref`, `patch-id`, `config`);
  - file-output flags (`--output`, `-o`), `git commit`, branch mutations (`git branch -d|-D|-m|-M`) and linked-worktree
    checks;
  - `go test` in every form (`go.test-raw`, owner 2026-12-10: rtk's summary once reported all passed while a package
    failed past its 10 MiB input limit); `go build` stays compacted (`go.compact`);
  - commands rtk only grows or garbles: `git add|push|checkout|fetch` (it appends an `ok` line), short status
    (`git status -s`, `git.status-short`) and `ls` of two or more paths (`ls.many-paths`: rtk merges the listings
    without their path headers).
- **Decision log:** each shim call appends a `shellwrap.Decision` (`shell-decisions` v2) to
  `state/rtkwrap/decisions.jsonl` with `surface`, `tool`, `verdict`, `reason`, `rule`, `cwd`, `flags`, `argc` and
  `pid`, never flag values.
- **Truncated output:** when `rtk` prints `[full output: rtk recall <hash>]`, read it with `rtk recall <hash>` or run
  `rtk bypass <cmd>` rather than re-running the wrapped command.
- **Single files:** use `Read`, not `cat` or `head`.
- **Shell (`bash` / `sh` only):** harness shell execution standardizes on `bash` or POSIX `sh` (never `zsh`); in hosts
  whose built-in command tool defaults to `zsh`, wrap commands in `bash -c '...'` / `sh -c '...'` or use MCP
  `run_script` / `ctx_execute` (`language: "bash"` or `"sh"`).
- **Code mode** (`CODEMODE=on|off`, switched at any time in Claude Code with `/codemode on|off`,
  `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `OPENCODE_FLAGS=full_codemode`, or a `state/rtkwrap/sessions/<session>` file,
  `shell-codemode` v1) turns wrapping and the `mask` hook's output trimming off for the session (`verdict: raw`,
  `reason: codemode`) and strips typed `rtk <tool>` / `rtk bypass` prefixes (`verdict: stripped`), so scripts receive
  exact stdout. It stays session-wide: under Claude Code's Code Mode a script's Bash call reaches `tool.call` with
  nothing that tells it from the model's own.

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

- **Goroutines, single agent (`run_goroutines`):** when a turn needs 2+ independent `slice` queries, shell/Python
  scripts, or MCP `call` steps, batch them in one `run_goroutines` call (`key`, optional `after`/`owns`, `read_only:
  true`, upstream outputs in `CODEMODE_DEPS`). Tasks run concurrently in Go goroutines (~30–300 ms) with zero subagent
  cold-start or prompt re-send. The reply shares `max_output_bytes` (16 KiB by default, `-1` uncut) across the tasks; a
  longer output is indexed and cut to a preview that names its `exec:goroutines-…` path for `ctx_search`.
- **Single-pass raw scripting (`run_script`):** use `bash`, `sh`, `python`, `javascript`, or `go` to join or filter
  SQLite, JSON, or multi-file state in one turn (`CODEMODE=on`, raw output without `rtk` truncation). Pass
  `read_only: true` on inspection scripts to skip the post-run worktree mtime walk; omit it on scripted edits to get
  automatic formatting and lint feedback.
- **Deterministic ops tools (`verify_changes`, `fleet_sync`, `worktree_lane`):** invoke one-call parallel readiness
  checks (`review verify`), tailnet fleet status/rollout (`remote sync`), and worktree lane CRUD/gate/land/sweep
  (`worktree create` makes a real branch plus `worktree/<lane>`; ask the user `from`: main or current, never choose it;
  it auto-warms a Pi worker in the new directory); in Claude Code TUI mods, `/verify-changes`, `/caps`,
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
