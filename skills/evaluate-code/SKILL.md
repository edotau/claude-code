---
name: evaluate-code
description: >-
  Audit existing work: run the multi-family diff review loop (simplify, parallel other-family reviewers, triage, fix
  pass, refs/lanes-review/<patch-id> receipt), review a PR, plan or skill, judge a claimed-done result
  (VERIFIED/REFUTED), and score complexity and tech debt. Use when reviewing a lane diff or PR, auditing code quality,
  vetting a plan or SKILL.md, checking a "done" claim, or verifying a branch before landing.
schema: 1
inputs:
  base:
    type: string
    default: HEAD
    description: Base git ref or revision range to diff against
  level:
    type: string
    default: MEDIUM+
    enum: ["CRITICAL", "HIGH+", "MEDIUM+", "all"]
    description: Minimum severity level reported and fixed
  fix:
    type: bool
    default: false
    description: Run simplify and fix passes on open findings at or above the fix bar
  rounds:
    type: int
    default: 1
    description: Maximum review-and-fix rounds (1 to 3)
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:memory
  - cli:rg
metadata:
  scope: global
  paths:
    - "internal/flow/review/**"
    - "internal/flow/lane/**"
    - "internal/tools/skilldoc/**"
    - "skills/evaluate-code/**"
  version: "2.0.0"
---

# Evaluate Code

Review existing work and return cited findings plus one verdict. Read-only unless `inputs.fix` is set; judge, plan
and skill audits never edit. Severity levels and the fix bar: `rules/quality.md` → Completion.

## When to use

- A lane or branch diff before it lands through the merge train (`skills/using-git-worktrees/SKILL.md`).
- A PR, a plan in the plans directory (`claude-code paths plans`), a `SKILL.md`, or a claimed-done result.
- A complexity or tech-debt pass over a package.
- **Not for:** a one-line typo where `go build ./... && go vet ./...` and a live check suffice.

## Pick your path

| Input | Path | Verdict vocabulary |
| --- | --- | --- |
| Lane diff, branch, PR | **Review loop** (stages below) | `SHIP`, `FIX REQUIRED`, `BLOCK` |
| Plan or task brief | [Plan audit](references/audits.md#plan-audit) | `READY`, `NEEDS CLARIFICATION` |
| `SKILL.md` | [Skill audit](references/audits.md#skill-audit) | `SHIP`, `FIX REQUIRED`, `BLOCK` |
| "It's done" claim | [Judge](references/audits.md#claimed-done-judge) | `VERIFIED`, `VERIFIED WITH CAVEATS`, `REFUTED` |
| Package or repo | [Tech debt](references/audits.md#complexity-and-tech-debt) | ranked table, no verdict |

## Review loop

`internal/flow/review/loop` runs it over committed `base..HEAD`. Findings go to the ledger
`<StateDir>/reviews/<patch-id>.json`. A `SHIP` also writes an advisory receipt on `refs/lanes-review/<patch-id>`.

- **Scope first.** Pick one explicit range: uncommitted (`rtk git diff HEAD` plus untracked files), one commit, or
  `<base>...<head>`; never assume `main`. Map blast radius with `claude-code graph impact --diff <base>..HEAD`.
- **Reviewers.** Each round runs the two families of `claude`, `gpt`, `gemini` other than the author's, in fresh
  context: diff shard, touched files and graph callers, never the author's report. Round 1's first reviewer takes
  the `simplify` lens and the last takes `robustness`. A fallback that changes a reviewer's family fails the run.
- **not_run.** A reviewer that fails or returns unparsable output is retried once, then marked `not_run`, never zero
  findings. If no reviewer judged, the verdict is `unjudged`, never `SHIP`. A shard no reviewer judged makes the
  round `FIX REQUIRED`.
- **Rounds.** 1 by default and 3 at most. The runner returns at the first round that is not `SHIP`
  (`internal/flow/review/loop/runner.go:78`). The main session then fixes the open findings and runs one round in
  the final phase, with no fix pass. A clean round does not settle findings that an earlier round of the same patch
  left open.
- **Stops.** Triage reports `clean`, `handover` (MEDIUM+ still open after the last round), `churn` or
  `high-repeat`. If a finding comes back after a fix, rewrite the mechanism instead of patching the same spot again.
- **Landing.** The lane gate and train do not read review refs (`internal/flow/lane/gate/runner.go:1`). A clean
  review is a process requirement before you enqueue the lane.

### Resolving findings

Resolve each finding once (`internal/flow/review/loop/settle.go:16`); its severity never changes.

| Level | Allowed resolutions |
| --- | --- |
| `CRITICAL`, `HIGH` | `fix`, or `contest` with a repository-relative `file:line` when factually wrong; never escalate |
| `MEDIUM` | `fix`, `contest` (cite), `escalate` |
| `LOW` | optional below the bar; the ledger keeps it; main may file it as `techdebt` |

Every resolution needs a reason. Missing tests are never techdebt (R39); proposed restrictions are dropped (R40).

### Step scope: Collect diff and blast radius

```yaml
key: scope
kind: builtin
use: review.scope
output:
  patch_id: string
  files: "[]path"
  reviewers: "[]string"
```

### Step simplify: Tighten changed code and comments

With `inputs.fix`: fold duplicate logic, hold the complexity caps, then run `go build ./... && go vet ./...`.

```yaml
key: simplify
kind: agent
performer: worker
needs: [scope]
when: inputs.fix == true
input_from:
  files: scope.files
owns: ["**"]
output:
  changed_files: "[]path"
  net_lines: int
check: [schema, owns, command]
```

### Step reviewers: Run parallel other-family reviewers

```yaml
key: reviewers
kind: fan_out
performer: scout
context: fresh
read_only: true
over: scope.reviewers
max_parallel: 3
needs: [scope, simplify]
input_from:
  files: scope.files
output:
  verdict: "SHIP | FIX_REQUIRED | BLOCK"
  findings: "[]string"
check: [schema, cites]
on_fail:
  retry: 1
  then: placeholder
  text: "(Reviewer timed out / recorded as not_run)"
```

### Step triage: Merge findings and apply fix bar

```yaml
key: triage
kind: builtin
use: review.triage
needs: [reviewers]
output:
  verdict: "SHIP | FIX_REQUIRED | BLOCK"
  open_count: int
  stop: string
```

### Step fix-pass: Resolve open findings at or above the fix bar

```yaml
key: fix-pass
kind: agent
performer: worker
needs: [triage]
when: inputs.fix == true && triage.open_count > 0
owns: ["**"]
output:
  resolved: "[]string"
  contested: "[]string"
  unfixed: "[]string"
check: [schema, cites, owns, command]
```

### Step stamp: Write content-addressed review ref

Write the ledger every round. When the last round is `SHIP`, also CAS the `ReviewVerdict` (`schema: 1`) onto
`refs/lanes-review/<patch-id>`. The verdict survives a rebase that leaves the patch-id unchanged. If the receipt
write fails, a note is added to the ledger and the verdict is unchanged.

```yaml
key: stamp
kind: builtin
use: review.stamp
needs: [triage, fix-pass]
output:
  ref: string
  patch_id: string
  verdict: string
```

## Lenses

Report changed-code findings at more than 80% confidence, verified in code, merged and listed all at once.

- **Correctness:** nil and bounds checks, cleanup, races, input checks at boundaries, error propagation.
- **Layering:** imports go downward only, per `internal/assets/layers.toml`; confirm with `claude-code graph check`.
- **Cross-boundary:** for a changed signature, flag, file format or state schema, read the producer and every caller
  from `graph callers` together.
- **Complexity caps:** `func_lines <= 50`, `file_lines <= 1200`, `max_imports <= 25`, `max_nesting <= 4` and
  `comment_len <= 120`, as reported by `claude-code graph check`.
- **Surgical scope:** every line traces to the task; flag unrelated reformatting, unused knobs and single-use
  abstractions (`rules/principles.md`).
- **Performance:** a finding without a measured number is a hypothesis until it is timed.

## Report

- Verdict alone on the first line; for a review add the stop reason, rounds and `refs/lanes-review/<patch-id>`.
- Order findings `CRITICAL` → `LOW`, each with an exact `file:line`, the failure mode and the minimal fix.
- Diff verdicts: `SHIP` means nothing is open at or above the bar. `FIX REQUIRED` means a HIGH or MEDIUM finding is
  open and nothing is CRITICAL. `BLOCK` means any CRITICAL finding is open.
- End with `UNFIXED: none` or `UNFIXED: <item>; <item>`.

## Gotchas

- A `not_run` reviewer is a gap, not a clean result. Rerun the reviewer or report the gap.
- Do not reopen `Settled` items unless a new edit invalidated the `file:line` proof they cite.
- A producer passing alone proves nothing about a cross-boundary change; run every consumer path.
- Never soften a failure or inflate a caveat. Readers act on the verdict words, so the set is closed.
