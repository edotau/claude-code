---
scope: global
---

# Code Review & Audit Reference (`claude-code review` / `claude-code agents review`)

Single-pass static+LLM code review, finding settlement, blocking+async fix loop, and deterministic audits implemented
natively in Go (`internal/dispatch/review`, `review.EvaluateProgram` in `internal/dispatch/review/eval_flow.go`).

## Commands

```bash
claude-code agents review run --format stream                                                    # single pass
claude-code agents review run --no-llm --format stream                                           # static-only (~50ms, $0)
claude-code agents review run --level HIGH+ --max-findings 8 --reviewers 2 --focus bugs,security # targeted deep pass
claude-code agents review run --async-fix --format stream                                        # HIGH+ inline, MEDIUM async
claude-code agents review run --fix --max-async-rounds 3 --format tree                           # blocking+async Go loop
claude-code agents review run --benchmark [<targets>...] --mode converge --delta-bps 100         # benchmark opt/regress loop
claude-code agents review simplify [<paths>...] [--base main]                                    # size/nesting/comment check
claude-code agents review simplify --doc-sweep [--fix] [--land] [<paths>...]                     # codegraph comment sweep
claude-code agents review settle <patch-id> <finding-id>... --resolution fix --reason "<why>"    # settle open findings
claude-code agents review fix [<patch-id>] --level MEDIUM --max-findings 10 --max-iter 3         # async single-lane loop
claude-code agents review audit plan <plan.md>                                                   # READY | NEEDS CLARIFICATION
claude-code agents review audit skill <dir|file>                                                 # SHIP | FIX REQUIRED
claude-code agents review audit debt [<paths>...]                                                # ranked TODO/graph hotspots
claude-code agents review audit --benchmark [<targets>...]                                       # read-only bench baseline
```

## Single-pass review & two-tier triage

1. **Static pre-pass (~50 ms, \$0):** `review simplify` + `graph check` on changed files (`--no-llm` stops here).
2. **Other-family reviewers:** resolves non-author families (`gpt`, `gemini`, `claude`); default `1` reviewer, auto-bumped
   to `2` on `auth/`, `vault/`, `redact/`, `proxy/`, `ssh/`, `remote/`.
3. **Two-tier gate (`blocking` vs `async`):** deduplicates (`+/-3` lines) and splits open findings into
   `blocking_count` (`CRITICAL` + concrete `HIGH` bugs) vs `async_count` (`MEDIUM`/`LOW`). Pass `--check-overlap
   --next-files <paths>` to hold overlapping `MEDIUM` fixes until the next task lands.
4. **Blocking + async fix loop (`--fix` / `review.EvaluateProgram`):** fixes blocking findings synchronously (up to 3
   rounds), hands `MEDIUM` findings to `review.async_loop` in one reused `review-fixes` worktree lane, and CAS-stamps
   `refs/lanes-review/<patch-id>` on `SHIP`.

## Resolving findings & audit verdicts

Resolve each finding once (`review settle`) with `--reason`. Missing tests are never `techdebt` (R39); proposed
restriction hooks are dropped (R40).

| Level | Allowed resolutions |
| --- | --- |
| `CRITICAL`, `HIGH` | `fix`, or `contest` with repo-relative `file:line` proof; never escalate |
| `MEDIUM` | `fix`, `contest` (cite), `escalate`, or `techdebt` after 3 rounds |
| `LOW` | optional below bar; main may file as `techdebt` |

| Audit / Review Mode | Verdict vocabulary |
| --- | --- |
| Diff / PR review (`review run`) | `SHIP`, `FIX REQUIRED`, `BLOCK` |
| Plan audit (`review audit plan`) | `READY`, `NEEDS CLARIFICATION` |
| Skill audit (`review audit skill`) | `SHIP`, `FIX REQUIRED` |
| Claimed-done judge (reproduce on real input + negative control) | `VERIFIED`, `VERIFIED WITH CAVEATS`, `REFUTED` |
| Tech-debt scan (`review audit debt`) | Ranked table by `Priority = (Impact + Risk) * (6 - Effort)` |

Report verdict alone on line 1, cited `file:line` findings `CRITICAL -> LOW`, then `UNFIXED: none` or
`UNFIXED: <items>`. Gotchas: `not_run` yields `unjudged` (never `SHIP`); `hedged` (cut off 1 min after a peer judged
its shard) does not; lane `gate`/`train` do not read review refs.
