---
name: problem-solving
description: >-
  Evidence-driven workflow for tasks, bugs, plans, and design checks: classify scope, orient with memory recall and
  codegraph blast radius, apply the smallest verified change, check layers and live behavior, and report
  outcome-first. Use for debugging, root-cause analysis, planning changes, resolving check-vs-spec conflicts, acting
  on review feedback, or stress-testing ideas.
schema: 1
inputs:
  task:
    type: string
    required: true
    description: Concrete problem, question, or change request
  mode:
    type: string
    default: full
    enum: ["full", "plan", "diagnose"]
    description: "Execution mode: full (solve + verify), plan (orient + plan only), diagnose (read-only analysis)"
  targets:
    type: list
    description: Optional files, packages, or symbols to orient on
  review:
    type: bool
    default: false
    description: Run single-pass static+LLM review (review.run) after verification
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:memory
  - cli:review
  - cli:rg
metadata:
  scope: global
  paths:
    - "skills/problem-solving/**"
  version: "3.0.0"
---

# Problem Solving

Evidence-first execution for tasks, bugs, plans, and reviews. Ground every claim in primary sources and live command
output, make the smallest correct edit, and report outcomes without process scaffolding.

## Modes & routing

| Mode / Ask | Action | Deliverable |
| --- | --- | --- |
| **Trivial** (one-line typo, obvious mechanical edit) | Edit directly, run build/vet + live check | 1-2 line result |
| **Diagnose / Question** (`mode: diagnose`, "why is...") | Read-only investigation; **change nothing** | Cited findings + one recommendation |
| **Plan** (`mode: plan`, ambiguous or multi-part) | Orient, decide, write dated plan (`docs/templates/plan.md`) | Plan in `claude-code paths plans`, stop |
| **Full task** (`mode: full`, "fix", "build", "change") | Orient -> decide -> edit -> verify | Verified change + outcome-first report |

Load deeper playbooks only when needed:
- Verification order & claim discipline: [verify.md](references/verify.md)
- Check-vs-spec conflicts & twin-defect sweeps: [notes.md](references/notes.md)
- Acting on review findings: [feedback.md](references/feedback.md)
- Stress-testing an early idea before planning: [brainstorm.md](references/brainstorm.md)

## Five-phase loop

1. **Classify & define done.** Pick the mode above and state one observable done criterion (exact command output,
   changed metric, or verified behavior). Ask one pointed question (today, options, recommendation) only when two
   materially different deliverables exist and code cannot settle it. For mid-task choices, decide and act.
2. **Orient with tools before guessing.**
   - Recall prior decisions and gotchas (`claude-code memory recall <terms>`).
   - Map definitions, callers, and blast radius (`claude-code graph symbol|callers|impact`).
   - Batch independent file reads in parallel. Never fabricate a signature, flag, or config key from memory: read the
     source or run `<cmd> -h`.
   - Time-box research: stop after two fruitless lookups and surface what is missing.
3. **Commit to one approach.** Name the exact files and surfaces to touch, plus one line on why discarded alternatives
   lost. If a check and the spec disagree, follow authority order (`user > spec > check > current code`,
   [notes.md](references/notes.md)) — never warp product code to fit a wrong check.
4. **Act surgically.**
   - Every diff line traces to the ask (`rules/principles.md`).
   - When fixing a bug, sweep the repo (`graph callers` / `rtk rg`) for twin sites of the same defect and fix or list
     them.
   - Cap retry loops: after 3 failed fix-and-verify cycles on one issue, stop and hand back what you tried, the actual
     output, and your hypothesis.
5. **Verify by observation & report outcome-first.**
   - Run verification in this turn and read its output ([verify.md](references/verify.md)): `go build ./...`,
     `go vet ./...`, `claude-code graph check`, live check on real input (+ negative control), and
     `claude-code review run` when ready to land.
   - Report outcome first, exact commands/results, any skipped follow-ups (install, restart, sync), and close
     implementation reports with `UNFIXED: none` or `UNFIXED: <item>; <item>`. Never leak internal step numbers or
     working-note tags into user prose.

## Workflow stages

### Step recall: Load relevant decisions and prior context

```yaml
key: recall
kind: builtin
use: memory.recall
input_from:
  query: inputs.task
output:
  total_bytes: int
```

### Step impact: Map blast radius across target files or symbols

```yaml
key: impact
kind: builtin
use: graph.impact
needs: [recall]
input_from:
  targets: inputs.targets
output:
  hits: "[]object"
```

### Step solve: Implement minimal change and run live check

```yaml
key: solve
kind: agent
performer: worker
needs: [recall, impact]
when: inputs.mode == "full"
owns: ["**"]
output:
  changed_files: "[]path"
  verification: string
  unfixed: "[]string"
check: [schema, owns, command]
```

### Step check: Verify downward layer rules and quality caps

```yaml
key: check
kind: builtin
use: graph.check
needs: [solve]
when: inputs.mode == "full"
output:
  passed: bool
  waived: int
```

### Step review: Optional single-pass static+LLM review

```yaml
key: review
kind: builtin
use: review.run
needs: [check]
when: inputs.review == true && inputs.mode == "full"
output:
  id: string
  patch_id: string
  verdict: string
  open_count: int
```

## Gotchas

- Aggregate counts (grep/graph hit counts) are candidate lists, not proof — open cited lines before claiming.
- Fix root causes, not symptoms: trace a failure to the first wrong value before adding guards.
- Re-run one claim and read the diff before trusting a subagent report.
- Never silently weaken a check, add a waiver to pass `graph check`, or leave scratch files behind.
