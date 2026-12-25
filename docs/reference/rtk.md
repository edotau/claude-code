---
scope: harness
paths:
  - "internal/tools/shellwrap/**"
  - "internal/platform/shell/**"
  - "internal/assets/shell/**"
  - "internal/hooks/rewrite/**"
  - "cmd/rtkwrap/**"
---

# rtk Reference: Shell Output Rewriting

How the `rewrite` hook and the `bin/.rtkwrap` PATH shim (`cmd/rtkwrap`, `internal/tools/shellwrap`) decide what shell
output reaches a model. What an agent does about it is the rule: [rules/tools.md](../../rules/tools.md).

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
- **Code mode** (`CODEMODE=on|off`, switched at any time in Claude Code with `/codemode on|off`,
  `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `OPENCODE_FLAGS=full_codemode`, or a `state/rtkwrap/sessions/<session>` file,
  `shell-codemode` v1) turns wrapping and the `mask` hook's output trimming off for the session (`verdict: raw`,
  `reason: codemode`) and strips typed `rtk <tool>` / `rtk bypass` prefixes (`verdict: stripped`), so scripts receive
  exact stdout. It stays session-wide: under Claude Code's Code Mode a script's Bash call reaches `tool.call` with
  nothing that tells it from the model's own.
