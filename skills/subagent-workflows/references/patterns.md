# Agent Design Patterns (this harness)

Each pattern maps to something the rebuild runs today. Serves `../SKILL.md` Phase 0: pick the shape here and fill
each node with a leaf type.

## Execution mode: subagents and plan waves

Leaves stay terminal; the main session holds the plan (`../SKILL.md` → Who holds the plan). Concurrency:
`../SKILL.md` → Phase 2.

## Patterns we run

The sections below describe task shapes. Every leaf gets a brief per `../SKILL.md` → Handoff contract.

### Pipeline

```text
scope: find -> merge findings -> re-derive blind -> fix -> cheap checks
```

A workflow skill's typed stages run this in one engine (`internal/flow/workflow`).
Each stage names what it needs, what it owns, and how its output is checked.
The worked example is `skills/evaluate-code/SKILL.md`.

### Fan-out / fan-in

- Manual form: one `claude-code agents dispatch` (or host subagent call) per disjoint part, all started together;
  fan-in reads every diff and the seams between leaves (`../SKILL.md` Phase 3).
- Typed form: a workflow `kind: fan_out` step over a list of slices, up to `max_parallel` (default 5) at once; each
  writing worker declares `owns`, and overlapping `owns` or workdirs fail the step before any worker starts. A
  worker that ends on its `on_fail` placeholder is recorded `not_run`, never as clean.

### Expert pool

```text
task -> size -> repair | audit | evaluate | plan
```

- Size by `rules/workflow-tree.md` → Scope tiers; [choose the agent by job](agent-verbs.md#choose-an-agent).

### Producer-reviewer

```text
fix -> cheap checks -> other-family review -> fix the findings
finder claim -> blind re-derivation from file:line + symptom -> reproduced | dropped | unverified
```

- A re-deriver never sees the finder's reasoning. `claude-code review loop` runs reviewers with fresh context, from
  families other than the author's; a round with no judged reviewer is `unjudged`, never clean.

### Supervisor

```text
main -> explore -> plan -> parallel leaves -> review -> land
```

- Ownership: `../SKILL.md` → Handoff contract. Run state: `claude-code agents tree` and `agents status`; proof an
  agent ran is its dispatch record (`route`, `plan.hops`, `status`).

### Sequential plan and tournament

- Sequential plan: dispatch each dependent task when `claude-code plan ready <plan>` lists it.
- Tournament: measure a baseline, send the same brief to each candidate route in its own lane, then measure the
  results. A tie is not a win. Keep the losing lanes for the owner's decision; land the winner's lane.

### Not used

Peer-to-peer agent debate (refute and re-derive are one-way and blind); loops that run until a reviewer finds nothing
(the review loop runs one round by default and up to `--rounds`); saved script workflows outside the typed stages.

## Split vs merge; skill vs agent vs brief

- An agent file (`agents/*.md`) is a role that recurs; a skill is a method several roles follow; a brief is one task.
- Split a role when two jobs need different tools or read-only versus writing access; merge two roles whose briefs
  read the same.

## Lessons

- Stream discovery into fixes; review belongs to each lane before it lands.
- Re-derive blind, and treat a failed re-derivation as unverified, never refuted.
- A fixer whose hand-back is not `DONE` is unfinished even when the checks pass.
- Route findings to the package that owns the file.
- Revert a leaf's out-of-scope hunk; a leaf never "fixes" files outside its list.
