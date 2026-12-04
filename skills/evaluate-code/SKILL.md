---
name: evaluate-code
description: >-
  Audit existing work (/code-review variant): diff/PR review, transcript audit, claimed-done judge
  (VERIFIED/REFUTED), tech debt, skill review and `claude-code review` detectors. Use for "review my
  code/PR/diff/skill", "audit/judge this", "vet this plan", "check complexity", "tech debt".
metadata:
  version: 4.0.0
---

# Evaluate Code

Review existing work: findings and a verdict, read-only unless the lane review permits fixes
(`rules/quality.md` → Completion). Judge and task-review modes remain read-only.

## Pick your path

- Diff/PR → **Review a diff**; transcript → **Audit a transcript**; debt → **Tech debt**.
- Claimed-done → `references/judge.md`; task brief/plan → `references/task-review.md`.
- Skill/plugin → `references/codex-skill-plugin-review.md` (carried `codex` ask).
- A/B skill-rule eval → `references/eval.md`.

## Audit a transcript

Grade each step against the brief's `Method:`: **followed**, **skipped**, **faked** (claimed without observation).
Run **Detectors** first; name each skip/fake's risk from `references/failure-modes.md`, score with
`references/judge.md`, then give a short table and the highest-value fix. Apply only if asked.

## Tech debt

Scope a module or repo. Inspect files changed in the last ten commits (fallback: tracked files) and search
`TODO|FIXME|HACK|XXX|NOQA` with `git grep -n -E`; read files with the most markers.
Score each item 1–5 on Impact, Risk, Effort: `Priority = (Impact + Risk) × (6 − Effort)` (max 50).
Give the top three fixes, highest first: `| Score | Category | File(s) | Description | Impact | Risk | Effort |`.
A missing test is no item (R39). When asked to fix, apply the top item, rerun the search, continue;
stop at a design decision.
Adapted from anthropics/knowledge-work-plugins (engineering), Apache-2.0.

## Lenses

Report changed-code findings at >80% confidence. Verify in code, consolidate similar findings and list all at once,
including style; fixing LOW is optional (`rules/quality.md` → Completion). Check matching language rules
(`docs/reference/languages.md`) alongside `rules/quality.md`.

### Discipline — the four principles

For >20 changed lines or unfamiliar code, apply `rules/principles.md`:
**1 Clarify** (silent interpretation of ambiguity: ask, don't decide), **2 Simplicity** (flag; simplify pass fixes),
**4 Goal-Driven** (criteria concrete and verified) are should-fix. **3 Surgical** (unrelated formatting, comments,
refactors) is a nit, should-fix when it hides the change. Detectors: `references/detectors.md`;
examples: `references/anti-patterns.md`.

### Performance

For queries, data loops, hot paths or speed/memory reviews, measure first.
Use `references/performance.md`.

### Cross-boundary

For signatures, argv/env builders, flags, formats and shared APIs, read producer and every consumer together.

### PR / API contract

Over ~200 lines, or touching shared modules, serializers/schemas, migrations or shared tables:
run both passes in `references/pr-and-api-review.md`.

## Detectors

`claude-code review <sub>` is advisory by default; `simplify --fail` gates `rtk make lint`.
Verbs, flags and enforcement: `references/detectors.md`.

## Review a diff

The lane gate for a diff is `claude-code review loop`; the steps below are the reviewer's own procedure.

The built-in `/code-review` quality reviewer loads this skill. Act as a fresh-context reviewer: read only the
diff, the spec, the context files (`--context`) and the settled list (never the author's implementation report).

1. Establish one explicit scope from the caller: uncommitted changes, one commit, or base-to-head. For uncommitted
   work, inspect `rtk git diff HEAD` and untracked files; for a committed range, use its requested base/head, not
   hard-coded `main` (`rtk git diff <base>...<head> --stat`). To check a historical commit, use an isolated checkout.
2. Mechanical static gate: pass the same base and changed paths, and state which tree was checked:
   `claude-code agents diff --base <base> --path <changed-paths> --check --gates lint,complexity` (`quality.md` →
   Verification Order; tests run once, at land, `testing-guidelines.md` → Land test).
3. Run detectors on changed files unless the brief already carries their output.
4. Apply lenses to diff/files, not session history. Checklist: `rules/quality.md` → Code Quality Checklist;
   severity and fix bar: `quality.md` → Completion; record each finding with `claude-code review resolve <ledger>
   <finding> fix|contest|escalate` (contest needs `--cite path:line`); `claude-code review round <ledger>` shows rounds,
   not-run reviewers and the stop.

## Review loop (R28)

Each lane runs `claude-code review loop --fix` (`--mode review`) on its diff in its lane gate before landing. Severity
levels (`internal/platform/severity`): `rules/quality.md` → Completion.

- **Report by default (owner, 2026-12-02):** a bare `review loop` runs one round, reports the findings and edits
  nothing (no simplify, no fix pass); a clean round still records the landing verdict. `--fix` fixes and reviews again
  until clean, up to `--rounds` (default 1, owner 2026-12-04; cap 3). `--land`, `--compete`, `--phase self` and `--rounds` above 1 turn `--fix`
  on. `--level` picks what is reported and fixed.

- **Who runs it (owner, 2026-12-02):** while the plan has open tasks, a background `claude` subagent runs the loop in
  the lane, fixes or contests every MEDIUM+ finding, commits in-lane and hands back its ledger; main starts the next
  task in its own lane, created from the reviewed lane's head when the dispatch table makes it depend on that lane. A
  stacked lane lands after its parent: `worktree land` rebases it onto the moved head and the land bar reviews its
  current diff, parent fixes included. Main lands the reviewed lane only when the returned ledger is clean for the
  current diff; a return at `handover`, `churn` or `high-repeat` with open
  findings goes to main for the resolution steps below. With no task left, main runs the loop itself, applies every
  fix, resolves any outstanding background review, and reports the plan finished only after a clean review, landing
  and the land test.

- **Fix bar** (`--level`, brief header `Fix:`; default `MEDIUM+`, others `CRITICAL`, `HIGH+`, `all`): the level is
  what is reported and fixed, and clean means no open MEDIUM+. CRITICAL and HIGH are fixed, or contested with a
  `file:line` cite only when factually wrong (never escalated or filed as techdebt); MEDIUM is fixed, contested or
  escalated. LOW is optional below the bar: `--level all` reports and fixes it, the ledger always keeps it, and main
  may file it as techdebt; a fixing session may ask once in one line only if the owner prompted in the last 10m
  (never wait). Aliases parse only (`p1`, `important`, `warn`, `nit`); output upper-case.
- **Rounds:** 1 by default (`--rounds`, cap 3), stopping at the first clean round; one loop per lane, never re-run to
  chase clean: open findings go to main, which fixes them and runs one `--phase final` round. After a non-clean round
  the fixer re-reads every open finding and fixes or contests it (cite) before the next round; in a linked lane the
  loop commits only that pass's edits (`fix(review): round N fixes`). Each round runs 2 other-family reviewers at once (3 when the diff spans
  4+ Go packages or touches safety hooks or settings); Go merges findings. Round 1 runs `skills/simplify/SKILL.md`
  first. Reviewers see only the diff, `--context` files and the settled list.
- **Reviewer routing:** reviewers follow the session pool (overlay `pool`, else `routing.pool`), e.g.
  `COWORKER_OVERLAY='{"pool":"databricks"}'` leads every hop on a Databricks row. Gemini reviewers get a 600s timeout;
  a cut-off reviewer's findings lines are kept and marked partial. A failed reviewer (not a canceled spare) files a
  `dispatch_degraded <agent> <class>` failure.
- **Spare reviewer:** when the count is automatic and one more other-family reviewer is ready, the round dispatches it
  too and goes on once the required count has completed; the rest are cancelled and left out of the round (`--dry-run`
  prints "a round goes on once N completed"). A typed `--reviewers`, a sharded round and `--phase final` wait for all.
- **Stage times:** the ledger's `stages` lists each stage's wall time in run order (`simplify`, `review N`, `fix N`,
  `land-test`, `recheck`, `land`); `claude-code review round <ledger>` prints them as one `stages:` line.
- **Compete (`--compete N`, default off):** from round N the fix pass runs two fixers at once, each in its own
  worktree of the lane's HEAD: one patches, one rewrites the shared mechanism. A candidate whose fixer or static gate
  fails is dropped; with two left, the round's first reviewer picks one and its patch is applied to the lane. `2` suits
  findings that survived a fix pass; it doubles that pass's fix tokens.
- **Stops:** `clean`; `handover` (MEDIUM+ open after round 3); `churn` or `high-repeat` (ledger repeat checks). A
  finding returning after a fix means rewrite the mechanism, do not re-patch.
- **After round 3 (owner, 2026-12-02):** at least 1 round, at most 3. A third round that leaves MEDIUM+ open exits to
  the main session (`handover`): main fixes or settles each open finding itself (`review resolve <ledger> <id>
  fix|contest|techdebt`) and finishes with one more round, `--phase final`: other-family reviewers, no fix pass. A
  finding there (`final`) is again main's to resolve, and that ends the reviewing: once every MEDIUM+ finding of the
  final round has a resolution, `worktree land <lane>` accepts them without another round and still runs the land
  test. `--phase self` (the fixer's own family, lower trust) stays a
  manual option and is no longer a step of this path.
- **Land bar and leftovers:** `worktree land` requires a clean ledger on the current change with no open MEDIUM+
  (`--no-verify` skips). Collector lanes (`worktree collapse`, `land --drain`, staged batch) get one review on the
  combined diff. Leftovers are fixed, contested (`file:line`), or filed as techdebt by main (never by the loop); test
  gaps (R39) and proposed restrictions (R40) are dropped. The Go round ledger (`claude-code review round <ledger>`,
  `review resolve`) tracks rounds, retry-once-then-`not run`, settle/cite rules, churn and stops.

## Verdicts

Put the verdict alone on the first line, evidence after.

- **Review:** **SHIP** = nothing open at or above the fix bar; **FIX REQUIRED** = HIGH or MEDIUM open, no CRITICAL;
  **BLOCK** = any CRITICAL (levels and bar: `quality.md` → Completion; `claude-code <agent> review` uses these too).
- **Judge:** `VERIFIED | VERIFIED WITH CAVEATS | REFUTED` (`references/judge.md`).
- **Task brief / plan:** `READY | NEEDS CLARIFICATION` (`references/task-review.md`).

## Gotchas

- A performance finding with no measured number is a hypothesis; label it so until it is timed.
- Exercise every consumer path before calling a cross-boundary seam verified; the producer alone proves nothing.
- Do not re-open `Settled` items unless new edits voided their cited `file:line` proof; they were already decided.
- An unreproducible claim is **UNVERIFIABLE**; that is a claim status, not a verdict.
- Never soften a failure or inflate a caveat; the verdict vocabulary is closed so readers can act on it.
