---
scope: global
---

# rtk Reference: `shellwrap` and Compact Shell Output

The rule table, evaluation order, shimmed tools, uncut-output cases and code mode. The short form is the rule:
[rules/tools.md](../../rules/tools.md).

Run model-facing shell commands in their compact `rtk` form via `internal/tools/shellwrap` and the standalone
`cmd/rtkwrap` (`bin/.rtkwrap`) PATH shim.

## Architecture and `< 5 ms` Shim (`internal/tools/shellwrap`)

- **Compiled rule table:** human-authored YAML rules (`internal/assets/shell/rules/*.yaml`) and word sets
  (`internal/assets/shell/words.json`, `shell-words` v1) compile via `internal/tools/shellwrap/rulegen` into static Go
  tables (`internal/tools/shellwrap/table_gen.go`) so `bin/.rtkwrap` starts in `< 5 ms` with zero YAML parsing on the
  hot path.
- **Evaluation order (`shellwrap.Decide`):** per command segment, `keep` rules evaluate first (first match wins, `any`
  tool rules before tool-specific rules), then `rewrite` rules (first match wins), then `wrap` rules (**last** match
  wins, preserving `rtk` table precedence), while `advise` notes collect independently. If any segment in a line is
  kept raw, the whole line runs raw.
- **Decision logging:** shim invocations append `shellwrap.Decision` (`shell-decisions` v2, `schema: 2`) to
  `state/rtkwrap/decisions.jsonl` (recording `surface`, `tool`, `verdict`, `reason`, `rule`, `cwd`, `flags`, `argc`,
  `pid`, and never flag values).

## Prefixed Commands and S3 Uncut Output

- **Shimmed tools (`shim_tools`):** `git`, `gh`, `go`, `grep`, `rg`, `find`, `ls`, `tree`, `diff`, `make`, `docker`,
  `kubectl`, `oc`, `curl`, `wc`, `ps`, `du`, `df`, `stat`, `jq`, `ssh`, `golangci-lint`. Use dedicated `Read` for
  single files rather than `cat` or `head`.
- **S3 pattern-selected and value output stays uncut:** commands whose output is pattern-selected or machine-parsed run
  uncut (`verdict: raw`, `action: keep`) so matching lines and exact bytes are never summarized away:
  - Pattern search (`git grep`, `rg`, `grep` when piped or pattern-selecting exact lines, or `rtk bypass <cmd>`).
  - Machine-readable flags (`--json`, `--format`, `--porcelain`, `-z`, `--null`, `-o json`, `-o yaml`).
  - Git value subcommands (`rev-parse`, `symbolic-ref`, `merge-base`, `ls-files`, `for-each-ref`, `cat-file`,
    `hash-object`, `write-tree`, `commit-tree`, `update-ref`, `patch-id`, `config`).
  - File-output flags (`--output`, `-o`), commits (`git commit`), branch mutations (`git branch -d|-D|-m|-M`), and
    linked-worktree checks.
  - `go test`, every form (`go.test-raw`, owner 2026-12-10): rtk's summary once reported all passed while a package
    failed, past its 10 MiB input limit; `go build` stays compacted (`go.compact`).
- **Truncated output:** when `rtk` prints `[full output: rtk recall <hash>]`, read it with `rtk recall <hash>` or run
  `rtk bypass <cmd>` rather than re-running the wrapped command repeatedly.

## Code Search

- **Symbols & call graph:** use `claude-code graph symbol <name>` to locate declarations,
  `claude-code graph callers <sym>` / `callees <sym>` for call edges, `claude-code graph dependents <pkg>` for
  importers, and `claude-code graph impact <target>` for blast radius (`rules/memory-graph.md`).
- **Text search:** use `rtk rg -n <pattern>` or `git grep -n <pattern>` for literal or regex text across tracked files.

## Code Mode

Setting `CODEMODE=on|only`, `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `OPENCODE_FLAGS=full_codemode` (or writing
`state/rtkwrap/sessions/<session>`, `shell-codemode` v1) disables `rtk` wrapping for that session (`verdict: raw`,
`reason: codemode`), and strips leading `rtk <tool>` or `rtk bypass` prefixes (`verdict: stripped`) so scripts receive
exact raw stdout.
