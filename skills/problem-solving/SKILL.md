---
name: problem-solving
description: >-
  Follow the evidence loop for a task, fix or plan: classify the ask, state assumptions, read the code and memory
  before acting, make the smallest change, verify by observation, and report outcome first. Use when starting any
  non-trivial request, debugging a failure, or deciding whether a plan is needed.
schema: 1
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
    - "skills/problem-solving/**"
  version: "1.0.0"
---

# Problem Solving

Classify the ask, find the evidence, change the least, verify on real input, report what you observed.

## When to use

- Any request that is not a one-line edit, and any failure whose cause is not yet known.
- **Not for:** reviewing a lane diff (`skills/evaluate-code/SKILL.md`) or memory upkeep
  (`skills/memory-upkeep/SKILL.md`).

## Workflow

### 1. Classify the ask

| Ask | Deliverable |
| --- | --- |
| Question ("why", "how", "should we") | Findings and a recommendation; change nothing. |
| Task ("fix", "add", "rename") | The completed change, verified. |
| Plan-first (multi-part, or a plan is requested) | A dated plan `YYYY-MM-DD-<slug>.md` in the plans directory. |

Find the plans directory with `claude-code paths plans`. A plan-only request stops once the plan is filed.

### 2. State assumptions

Write each assumption in one line before acting. Ask one question only when two materially different deliverables
are possible and evidence cannot settle it; give today's behavior, the options and a recommendation. Otherwise pick
the most defensible reading, say so, and continue.

### 3. Find the evidence

Read the code before proposing a change. Prefer the code graph to guessing:

- `claude-code graph symbol <name>` finds a definition; `graph callers <target>` and `graph callees <target>` show
  how it is used.
- `graph impact <target>` (or `--diff <rev>`) lists what a change reaches; `graph dependents <pkg>` lists importers.
- `claude-code memory recall <terms>` returns earlier notes and decisions; a settled decision is input, not a
  question to reopen. Cited code that moved shows up with `memory stale`.

For a failure, reproduce it first and read the real error; name the cause with a `file:line` before editing.

### 4. Make the smallest change

Edit existing files and extend the closest function, flag or type. Every changed line traces to the request; remove
only the orphans your change created. Note a defect outside scope in the report and leave it alone.

### 5. Verify by observation

Run in this order and stop at the first failure:

1. `go build ./...`
2. `go vet ./...`
3. `claude-code graph check` (layer rules and static quality)
4. A live check: run the changed command, flow or endpoint on real input and read the output.

The rebuild has no tests yet; the live check is the proof. Name the exact command you ran.

### 6. Report

- Lead with the outcome in one or two lines.
- What was verified, with the command and the result you saw.
- What was not verified, and why.
- Open decisions, each with a recommendation.

## Verify

- `go build ./... && go vet ./...` pass and `claude-code graph check` reports no new violation.
- The live check output is quoted in the report, not paraphrased.

## Gotchas

- Claiming done without a live check: a clean build proves it compiles, not that it works.
- Widening scope: a refactor or cleanup nobody asked for makes the diff unreviewable.
- Re-deriving a settled decision: run `memory recall` first and follow it unless new evidence contradicts it.
- Fixing the symptom: a guard that hides the error leaves the cause; find the first wrong value.
- Trusting a subagent's report: re-run one of its claims and read its diff before you repeat it as fact.
- Asking what the code can answer: read it, then ask only about the owner's intent.
