---
name: evaluate-code
description: >-
  Single-pass static+LLM code review, finding settlement, PR/plan/skill audits, and done-claim checks. Use when
  reviewing a diff or PR, auditing code quality, vetting a plan/SKILL.md, or verifying before landing.
schema: 1
inputs:
  base:
    type: string
    default: ""
    description: "Base git ref (default: merge-base with main, else HEAD~1)"
  head:
    type: string
    default: HEAD
    description: Head git ref to review
  level:
    type: string
    default: MEDIUM+
    enum: ["CRITICAL", "HIGH+", "MEDIUM+", "all"]
    description: Minimum severity reported and fixed
  max_findings:
    type: int
    default: 10
    description: Cap on deduplicated findings returned (0 = uncapped)
  reviewers:
    type: int
    default: 1
    description: Other-family LLM reviewers (default 1; auto-bumps to 2 on security/auth/vault/proxy paths)
  focus:
    type: string
    default: ""
    description: Comma-separated lenses (correctness, bugs, security, perf, simplify, robustness)
  no_llm:
    type: bool
    default: false
    description: Run pure-Go static pre-pass only (zero LLM tokens)
  fix:
    type: bool
    default: false
    description: Fix all open findings at or above the level in one batch
loop:
  max_iter: 3
  until:
    - "inputs.fix != true"
    - "review.unblocked == true"
  unchanged: review.patch_id
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:review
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
  version: "3.0.0"
---

# Evaluate Code

Single-pass review over committed diffs, PRs, plans, skills, or done claims. Read-only unless `inputs.fix` is set;
judge, plan, and skill audits never edit. Severity levels and the fix bar: `rules/quality.md` -> Completion.

## When to use

Use for a lane/branch diff before landing (`skills/using-git-worktrees/SKILL.md`), a PR, a plan, a `SKILL.md`, a
done claim, or a package tech-debt audit. Skip for one-line typos where `go build ./... && go vet ./...` suffices.

| Input | Path | Verdict vocabulary |
| --- | --- | --- |
| Lane diff, branch, PR | **Single-pass review** (`claude-code review run`, stages below) | `SHIP`, `FIX REQUIRED`, `BLOCK` |
| Plan or task brief | [Plan audit](references/audits.md#plan-audit) | `READY`, `NEEDS CLARIFICATION` |
| `SKILL.md` | [Skill audit](references/audits.md#skill-audit) | `SHIP`, `FIX REQUIRED`, `BLOCK` |
| Done claim | [Judge](references/audits.md#claimed-done-judge) | `VERIFIED`, `VERIFIED WITH CAVEATS`, `REFUTED` |
| Package or repo | [Tech debt](references/audits.md#complexity-and-tech-debt) | ranked table, no verdict |

## Quick CLI entry

```bash
claude-code review run --format stream                                                    # default single pass
claude-code review run --no-llm --format stream                                           # static-only (~50ms, $0)
claude-code review run --level HIGH+ --max-findings 8 --reviewers 2 --focus bugs,security # targeted deep pass
claude-code review settle <patch-id> <finding-id> --resolution fix --reason "<why>"       # settle open finding
claude-code review fix [<patch-id>] [--lane review-fixes]                                 # async fix in 1 reused lane
claude-code review run --async-fix --format stream                                        # review + non-blocking fix
claude-code workflow run evaluate-code --var fix=true --format tree                       # doc loop (up to 3 rounds)
claude-code workflow run evaluate-code --max-iter 5 --until 'review.open_count == 0' --var fix=true # override doc loop
```

## Single-pass design

`internal/flow/review/loop` runs one pass over `base..head`, writes `<StateDir>/reviews/<patch-id>.json`, and stamps
`refs/lanes-review/<patch-id>` on `SHIP`.

1. **Static pre-pass (~50ms, \$0):** `review simplify` + `graph check` on changed files (`--no-llm` stops here).
2. **Reachable pool:** routes resolve once per non-author family (`gpt`, `gemini`, `claude`); down vendors are skipped
   at pre-flight. Default `1` reviewer; auto-bumps to `2` on `auth/`, `vault/`, `redact/`, `proxy/`, `ssh/`, `remote/`.
3. **Parallel `(reviewer x shard)` + strict JSON Schema:** fresh read-only context with `ReviewOutputSchema()`,
   reporting only concrete high-confidence defects.
4. **Two-tier gate (`blocking` vs `async`):** `loop.Triage` merges duplicates (`+/-3` lines), filters by `--level`,
   and splits open findings into `blocking_count` (`CRITICAL` + `HIGH` bugs) vs `async_count` (remaining `MEDIUM`/`LOW`
   items). Foreground blocks **only** while `blocking_count > 0`.
5. **Async state-chaining loop (`2..3`):** once `blocking_count == 0` (`review.unblocked == true`), sequential tasks
   proceed immediately. Any remaining `async_count > 0` hands off to `review.async_loop` (`loop.LoopOrchestrator`),
   running ONE agent in ONE reused `Role: review` worktree (`review-fixes`, never `review-fixes-2..N`), chaining
   `LoopState` until `loop_completed == true` or `max_iterations = 3` (deferring remaining non-blocking items to
   `memory/techdebt/`).

### Resolving findings

Resolve each finding once (`internal/flow/review/loop/settle.go`); severity never changes. Every resolution needs
`--reason`. Missing tests are never techdebt (R39); proposed restrictions are dropped (R40).

| Level | Allowed resolutions |
| --- | --- |
| `CRITICAL`, `HIGH` | `fix`, or `contest` with repo-relative `file:line` proof; never escalate |
| `MEDIUM` | `fix`, `contest` (cite), `escalate`, or `techdebt` after 3 rounds (only `CRITICAL` and bug fixes block past 3) |
| `LOW` | optional below bar; main may file as `techdebt` |

### Step scope: Resolve diff range, static pre-pass, and reviewer pool

```yaml
key: scope
kind: builtin
use: review.scope
input_from:
  base: inputs.base
  head: inputs.head
  reviewers: inputs.reviewers
output:
  patch_id: string
  base: string
  head: string
  files: "[]path"
  reviewers: "[]string"
```

### Step review: Run static pre-pass, parallel LLM reviewers, and triage

Executes `review.run` (static pre-pass + hoisted parallel `(reviewer x shard)` with strict JSON Schema + `loop.Triage`
dedup/severity/cap) and writes the persisted ledger.

```yaml
key: review
kind: builtin
use: review.run
needs: [scope]
input_from:
  base: scope.base
  head: scope.head
  level: inputs.level
  max_findings: inputs.max_findings
  reviewers: inputs.reviewers
  focus: inputs.focus
  no_llm: inputs.no_llm
output:
  id: string
  patch_id: string
  verdict: string
  open_count: int
  blocking_count: int
  async_count: int
  unblocked: bool
  converged: bool
  loop_completed: bool
```

### Step fix-blocking: Fix CRITICAL and concrete bug findings synchronously

```yaml
key: fix-blocking
kind: agent
performer: worker
needs: [scope, review]
when: inputs.fix == true && review.blocking_count > 0
input_from:
  files: scope.files
owns: ["**"]
output:
  resolved: "[]string"
  contested: "[]string"
  unfixed: "[]string"
check: [schema, cites, owns, command]
```

### Step async-loop: Hand off non-blocking findings to detached single-worktree loop

```yaml
key: async-loop
kind: builtin
use: review.async_loop
needs: [scope, review]
when: inputs.fix == true && review.blocking_count == 0 && review.async_count > 0
input_from:
  patch_id: review.patch_id
  base: scope.base
  head: scope.head
output:
  started: bool
  lane: string
  worktree_dir: string
  reused: bool
  pid: int
  state_file: string
  async_count: int
  loop_completed: bool
```

### Step stamp: Write content-addressed review ref

When `review.verdict` is `SHIP`, CAS the `ReviewVerdict` (`schema: 1`) onto `refs/lanes-review/<patch-id>`. The
receipt survives rebases that leave the patch-id unchanged.

```yaml
key: stamp
kind: builtin
use: review.stamp
needs: [scope, review]
when: review.verdict == "SHIP"
input_from:
  patch_id: scope.patch_id
output:
  ref: string
  patch_id: string
  verdict: string
```

## Lenses & report

- `--focus`: `correctness`/`bugs` (nil, bounds, races, error paths), `security`/`robustness` (auth, redaction,
  cancellation, integrity), `perf` (measured hot-path costs), `simplify` (duplication, caps, invariants).
- Report verdict alone on line 1 (`SHIP`, `FIX REQUIRED`, `BLOCK`), findings `CRITICAL -> LOW` with `file:line` and
  minimal fix, then `UNFIXED: none` or `UNFIXED: <items>`.
- Gotchas: `not_run` yields `unjudged` (never `SHIP`); never reopen settled items unless cited proof changed; lane
  gate/train do not read review refs (`internal/flow/lane/gate/runner.go`).
