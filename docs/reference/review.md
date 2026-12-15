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
claude-code agents review run --bar HIGH+ --max-findings 8 --reviewers 2 --focus bugs,security # targeted deep pass
claude-code agents review run --async-fix --format stream                                        # HIGH+ inline, MEDIUM async
claude-code agents review run --fix --max-async-rounds 3 --format tree                           # blocking+async Go loop
claude-code agents review run --benchmark [<targets>...] --mode converge --delta-bps 100         # benchmark opt/regress loop
claude-code agents review simplify [<paths>...] [--base main]                                    # size/nesting/comment check
claude-code agents review simplify --doc-sweep [--fix] [--land] [<paths>...]                     # codegraph comment sweep
claude-code agents review settle <patch-id> <finding-id>... --resolution fix --reason "<why>"    # settle open findings
claude-code agents review fix [<patch-id>] --bar MEDIUM --max-findings 10 --max-iter 3         # async single-lane loop
claude-code agents review audit plan <plan.md>                                                   # READY | NEEDS CLARIFICATION
claude-code agents review audit skill <dir|file>                                                 # SHIP | FIX REQUIRED
claude-code agents review audit debt [<paths>...]                                                # ranked TODO/graph hotspots
claude-code agents review audit --benchmark [<targets>...]                                       # read-only bench baseline
```

## Reviewers edit

Owner ruling, 2026-11-26 ("allow reivews to make edits themselves to speed things up"), repeated 2026-12-15 ("not a
read-only at all"). A reviewer is a working agent, the same as an author:

- **Access:** tools and write access, on any agent, runner and route. `review run` asks for runner `pi` as its default
  route, as plan orders do; that is a default and not a requirement. `--pool` picks the pool.
- **Work:** confirm each defect in the checkout, fix it there with the smallest correct edit, and return it with
  `fixed: true` and `fix` saying what changed. `fixed: false` is for a fix that needs a decision or a file outside the
  diff.
- **Verdict:** taken from what is left unfixed. Fixed findings have resolution `fix`, are always listed and never count
  against `--max-findings`. A claimed fix is reopened when the checkout did not change during the run.
- **Commits:** reviewers leave edits uncommitted, since several share one checkout. In a lane the harness commits them
  and reviews the result before landing (`plan run`, `review fix`); in your own checkout they are yours to commit. No
  `refs/lanes-review` receipt is written for a patch whose fixes are still uncommitted.
- **Read-only is optional:** `agents dispatch --role reviewer --read-only` suits a quick look, where there is nothing to
  change and the answer comes back sooner. The caller picks it for that task; no default or role does.
- **`--fix`** adds the loop for what reviewers left open; it is not what allows them to edit. `--no-llm` edits nothing.

History, so it is not undone again: `1609de6a8` (2026-12-11) and `5ea6f9730` (2026-12-13) made the role read-only,
without tools and Pi-only in `exec.Supervisor`, `agents.RunDispatch`, the Pi driver, plan orders, swarm presets and the
reviewer prompt, against the first ruling. The result was reviews that could only judge the pasted diff: in the
2026-12-15 live run every non-Pi reviewer failed at launch, and Pi reviewers answered `BLOCKED` or made up numbers.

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
`UNFIXED: <items>`. Gotchas: `not_run` yields `unjudged` (never `SHIP`); `hedged` (cut off 15 min after a peer judged
its shard, so no fix is cut halfway) does not; lane `gate`/`train` do not read review refs.
