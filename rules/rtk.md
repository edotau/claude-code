# rtk — Compact Shell Output

**Write every model-read Bash call in its `rtk` form** (`rtk rewrite '<cmd>'`; empty = run as typed; `rtk-rewrite`
rewrites a miss in place and names it in a note).

- **Prefixed:** `git`, `gh`, `go`, `grep`, `rg`, `find`, `ls`, `tree`, `diff`, `make`, `docker`, `kubectl`, `oc`,
  `curl`, `wc`, `ps`, `du`, `df`, `stat`, `jq`, `ssh`, `golangci-lint`. Single files use Read, never `cat`/`head`;
  pipelines use `rtk read f` and prefix the first command (`rtk git log --oneline | head`).
- **No matches / truncated:** exit 1 on grep/rg/git grep is an answer (`|| true` for counts); follow
  `[full output: rtk recall <hash>]` rather than rerunning; use `rtk bypass <cmd>` for exact bytes.
- **As typed:** `claude-code`, `git grep`, `gofmt -l`, and vetoed commands (`internal/platform/rtkwrap/veto.go`).
- **Code search:** tracked files use `git grep -n` or `rtk rg -n`; symbols use `claude-code agents find`.
- **Code mode, the one exception:** `CODEMODE=on|only` (`--codemode`, vault, or `agents codemode`) disables rtk
  rewriting; precedence and veto list: `skills/subagent-workflows/references/dispatch-policy-details.md` → Code mode
  and rtk details.
- **Docs & init:** agent command blocks use `rtk`, human README stays bare; never run `rtk init`.
