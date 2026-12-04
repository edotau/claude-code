---
name: review-loop
description: >-
  Run the multi-reviewer diff evaluation workflow with code simplification, parallel other-family reviewers, finding
  triage, fix pass, and content-addressed review ref stamping. Use when reviewing a lane diff, auditing code quality,
  or verifying a branch before landing.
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
  - cli:rg
metadata:
  scope: global
  paths:
    - "internal/flow/review/**"
    - "internal/flow/lane/**"
    - "skills/review-loop/**"
  version: "1.0.0"
---

# Review Loop

Evaluate a lane or branch diff across multiple model families, enforce `rules/quality.md` caps and downward layering,
resolve findings at or above the fix bar, and stamp the content-addressed review ref `refs/lanes-review/<patch-id>`.

## When to use

- Reviewing a worktree lane diff before landing via the speculative merge train.
- Auditing uncommitted or committed changes against `rules/quality.md` and `internal/assets/layers.toml`.
- **Not for:** single-line typos where `go build ./... && go vet ./...` suffices.

## Workflow

### Step scope: Collect diff and blast radius

Compute the git patch-id, changed files, and `codegraph` blast radius (`graph impact --diff`), and select 2-3
other-family reviewers from the active routing pool.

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

When `inputs.fix` is enabled, fold duplicate logic, enforce `<= 50` line functions and `<= 120` char why-comments, and
verify `go build ./... && go vet ./...`.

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

Dispatch read-only reviewers in parallel with fresh context. Each reviewer sees only the diff, touched files, and
`codegraph` callers, never the author's self-report.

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

Deduplicate findings across reviewers, filter by `inputs.level` (default `MEDIUM+`), and compute the round verdict and
stop reason (`clean`, `handover`, `churn`, or `high-repeat`).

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

Fix every open `CRITICAL`, `HIGH`, and `MEDIUM` finding in place (or contest factually wrong claims with an exact
`file:line` citation), then re-run `go build ./... && go vet ./...`.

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

Record the `ReviewVerdict` (`schema: 1`) on `refs/lanes-review/<patch-id>` via atomic git-ref CAS so the verdict
survives rebases when the patch-id is unchanged.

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

## Verify

- `go build ./... && go vet ./...` passes on the reviewed checkout.
- `claude-code graph check` reports zero unwaived upward or sideways layer violations.

## Report

- Lead with the verdict (`SHIP`, `FIX REQUIRED`, or `BLOCK`), stop reason, rounds run, and `refs/lanes-review/<patch-id>`.
- List any remaining open or contested findings with `file:line` citations, ending with `UNFIXED: none` or
  `UNFIXED: <item>`.

## Gotchas

- Never treat a timed-out reviewer as zero findings — `on_fail.then: placeholder` records `not_run` explicitly because
  silent drops hide defects.
- Never escalate `CRITICAL` or `HIGH` findings; fix them or contest them with a verified `file:line` proof.
