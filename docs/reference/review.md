---
scope: global
---

# Code Review & Audit Reference (`claude-code review` / `claude-code agents review`)

Single-pass static+LLM code review, finding settlement, blocking+async fix loop, and deterministic audits implemented
natively in Go (`internal/dispatch/review`, `review.EvaluateProgram` in `internal/dispatch/review/eval_flow.go`).

## Commands

```bash
claude-code agents review run --format stream                                                    # single pass
claude-code agents review run --no-llm --format stream                                           # static checks only
claude-code agents review run --bar HIGH+ --max-findings 8 --reviewers 2 --focus bugs,security # targeted deep pass
claude-code agents review run --async-fix --format stream                                        # queue fixes only when unblocked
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

## Readiness checks

`claude-code review verify --all` runs gofmt on existing Go files tracked by Git or untracked and not ignored.
It skips Git metadata, including restore backups. The mods check uses the checkout's `mods/.claude-plugin/types`
when present. Otherwise it passes the main worktree's generated types to `tsc --noEmit` via `--typeRoots`.
If neither directory exists, the check reports `skip`. TypeScript errors still fail the check.

## Reviewers edit

Owner ruling, 2026-11-26 ("allow reivews to make edits themselves to speed things up"), repeated 2026-12-15 ("not a
read-only at all"). A reviewer is a working agent, the same as an author:

- **Access:** tools and write access, on any agent, runner and route. `review run` asks for runner `pi` as its default
  route, as plan orders do; that is a default and not a requirement. `--pool` picks the pool.
- **Work:** confirm each defect in the checkout, fix it there with the smallest correct edit, and return it with
  `fixed: true` and `fix` saying what changed. `fixed: false` is for a fix that needs a decision or a file outside the
  diff.
- **Verdict:** taken from what is left unfixed. Fixed findings have resolution `fix`, are deduplicated separately
  and never count against `--max-findings`. A claimed fix is reopened if the checkout did not change during the run.
- **Commits:** reviewers leave edits uncommitted, since several share one checkout. In a lane the harness commits them
  and reviews the result before landing (`plan run`, `review fix`); in your own checkout they are yours to commit. No
  `refs/lanes-review` receipt is written for a patch whose fixes are still uncommitted.
- **Read-only is optional:** `agents dispatch --role reviewer --read-only` suits a quick look, where there is nothing to
  change and the answer comes back sooner. The caller picks it for that task; no default or role does.
- **`--fix`** adds the loop for what reviewers left open; it is not what allows them to edit. `--no-llm` skips model
  reviewers, not separately requested fix stages.

History, so it is not undone again: `1609de6a8` (2026-12-11) and `5ea6f9730` (2026-12-13) made the role read-only,
without tools and Pi-only in `exec.Supervisor`, `agents.RunDispatch`, the Pi driver, plan orders, swarm presets and the
reviewer prompt, against the first ruling. The result was reviews that could only judge the pasted diff: in the
2026-12-15 live run every non-Pi reviewer failed at launch, and Pi reviewers answered `BLOCKED` or made up numbers.

## Single-pass review & two-tier triage

1. **Static pre-pass:** `CollectStaticAt` runs simplify and layer checks concurrently. A dirty checkout or a different
   target commit uses committed Go source for simplify. The context step reuses the layer report; without `layers.toml`
   it notes the skipped check. `--no-llm` substitutes a static judgment for the reviewers.
2. **Other-family reviewers:** the CLI tries `gpt`, `gemini`, `claude`, excluding the author. An ordinary run requests
   one reviewer, or two if a normalized path contains `auth/`, `vault/`, `redact/`, `proxy/`, `ssh/`, `remote/`,
   `secret`, `token` or `crypto` (case-insensitive). `--families` takes precedence over `--reviewers`; `--quorum`
   sets a minimum. The `--fix` workflow defaults to one reviewer even on those paths.
3. **Triage:** `Triage` merges same-file findings within three lines when claims match ignoring case or share at
   least three words. `review run` defaults to `HIGH+`; `--async-fix` and `--fix` default to `MEDIUM+`. At or above
   the bar, open `CRITICAL` and `HIGH` findings count as blocking; the rest count as async unless held.
4. **Fixes:** `--async-fix` queues background work only when no blocking finding remains. `--fix` runs
   `review.EvaluateProgram` (three iterations by default), fixing blockers inline before `review.async_loop` handles
   async work in the reusable `review-fixes` lane. The async loop defaults to three iterations, bounded to 1–5.
   The stamp stage requires `SHIP` and zero reported fixes; it updates `refs/lanes-review/<patch-id>` by compare-and-swap.

## Review state and recovery

- `Run` turns interrupts into cancellation so dispatches record cancellation rather than disappearing. Pinning both
  commits before context assembly keeps a moving branch from changing the patch named by the receipt. A completed
  parse survives late cancellation; retrying a timed-out reviewer would only repeat the wait.
- `--check-overlap --next-files <paths>` holds async fixes on direct or one-hop graph overlaps until the next task
  lands. An unavailable index leaves direct matches in force. `LoopState` preserves the target branch, pool and held
  paths for release across linked worktrees. `Open` belongs to the original patch; `FixOpen` and `ReviewPatchID` track
  the unlanded fix. `reviews/<patch-id>-loop.json` is loop state, not a review ledger.
- A fix commit changes the patch ID. `withCarry` includes every outstanding finding from the predecessor, even below
  the bar, because `handOn` supersedes the whole ledger. Each claim is limited to 240 runes. Static-only runs recompute
  checks but cannot rejudge those findings, so they do not supersede the predecessor.
- Renames with two distinct paths use a direct scan to preserve annotation order. Hunk splitting reserves space for
  four 20-character integers so rewriting the header cannot push a fitting fragment over budget.
- Batch blob lookup excludes paths with line breaks because each input must correspond to one `git cat-file` reply.
  A missing object has no body, so the next header still starts a new record. A missing `code_matches_claim` score
  must not turn into a risk flag through subtraction from one. Without embeddings, deduplication falls back to `buildPairs`.

## Resolving findings & audit verdicts

Resolve each finding once (`review settle`) with `--reason`. Use `--cite file:line` for a contest. The settlement
check rejects `techdebt` even for ambiguous test or coverage wording in the claim or reason (R39). Drop proposed
restriction hooks (R40).

| Level | Allowed resolutions |
| --- | --- |
| `CRITICAL`, `HIGH` | `fix`, or `contest` with repo-relative `file:line` proof; never escalate |
| `MEDIUM` | `fix`, `contest` (cite), `escalate`, or `techdebt` (the settlement check has no round minimum) |
| `LOW` | optional below bar; main may file as `techdebt` |

| Audit / Review Mode | Verdict vocabulary |
| --- | --- |
| Reviewer JSON | `SHIP`, `NEEDS_FIX` |
| Diff / PR round (`review run`) | `SHIP`, `FIX REQUIRED`, `unjudged` |
| `VerdictFromFindings` | `SHIP`, `FIX REQUIRED`, `BLOCK` (open critical at the bar) |
| Plan audit (`review audit plan`) | `READY`, `NEEDS CLARIFICATION` |
| Skill audit (`review audit skill`) | `SHIP`, `FIX REQUIRED` |
| Tech-debt scan (`review audit debt`) | Ranked table by `Priority = (Impact + Risk) * (6 - Effort)` |

Report verdict alone on line 1, cited `file:line` findings `CRITICAL -> LOW`, then `UNFIXED: none` or
`UNFIXED: <items>`. Open findings at the bar take precedence over incomplete coverage. Otherwise a clean round needs
coverage on every shard. Without explicit quorum, a `not_run` makes it `unjudged`; a `hedged` reviewer is excused
only if a peer judged that shard. With multiple reviewers, no `--require-all` and quorum at most one, the default
15-minute grace starts **after every shard has a judgment**, giving reviewers time to finish edits. The CLI allows
15 minutes for `opencode`, `gemini` and `codex`, 10 minutes otherwise. Lane `gate` and `train` do not read review refs.
