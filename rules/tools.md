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

## Decisions (`jev`)

Jev (`/v1/systemone`, `internal/platform/jev`) answers `choice`, `score` and `noul` questions with calibrated
probabilities; it advises and routes and never blocks. The eight enforceable rules, thresholds and formulas:
[docs/reference/system-one.md](../docs/reference/system-one.md).

- Every question contract and threshold lives in `internal/assets/decisions/defaults.json`, loaded through
  `jev.LoadRegistry`; no question string or threshold number sits at a call site.
- Fail open (R40): a nil client, an error or a timeout falls back to deterministic Go. Endpoints are loopback only,
  and `jev.Client` is wired through explicit constructors, never from an environment variable.
