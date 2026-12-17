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

A workflow skill's typed stages or Go builders (`workflow.NewGoroutinesOrchestrator`, `workflow.NewConcurrentAgent`,
`workflow.Parallel`, `workflow.DAG` in `internal/workflow`) run this in one engine. Each stage names what it needs,
what it owns, and how its output is checked. Handlers may return `workflow.ErrEarlyExit` to skip remaining stages
cleanly; `when:` guards and pure-Go pre-passes (`review run --no-llm`) short-circuit unnecessary LLM work. Worked
examples: `review.EvaluateProgram`, `workflow.BenchmarkProgram`, and `lane.CodegraphProgram` (`docs/reference/review.md`,
`docs/reference/benchmark.md`).

### Fan-out / fan-in

- Manual form: one `claude-code agents dispatch` (or host subagent call) per disjoint part, all started together;
  fan-in reads every diff and the seams between leaves (`../SKILL.md` Phase 3).
- Typed form: a workflow `kind: fan_out` step (or `workflow.Parallel` with `all`, `fail_fast`, or `best_effort` policy)
  over a list of slices, up to `max_parallel` (default 5) at once; each writing worker declares `owns`, overlapping
  `owns` or workdirs fail before any worker starts (`shared_workdir: true` lets writers share one checkout, as
  `doc-sweep` does, while `owns` must still be disjoint), and each slice forks working memory COW (`SessionForker`). A worker
  that ends on its `on_fail` placeholder is recorded `not_run`, never as clean. A failed step is retried up to
  `on_fail.retry` times (capped at 5) with a 2 s doubling, jittered pause (60 s cap) between tries.
- Stage `limits:` lists report-only caps (`name`, `budget`, `scope` default `stage`, `ceiling`, `warn_at`,
  `action: report`); `workflow inspect` flags an unknown budget, a non-positive ceiling or any other action.

### Expert pool

```text
task -> size -> repair | audit | evaluate | plan
```

- Size by `docs/reference/workflow.md` → Scope tiers; [choose the agent by job](agent-verbs.md#choose-an-agent).

### Producer-reviewer

```text
fix -> cheap checks -> other-family review -> fix the findings
finder claim -> blind re-derivation from file:line + symptom -> reproduced | dropped | unverified
```

- A re-deriver never sees the finder's reasoning. `claude-code review run` runs a static pre-pass (~50ms, \$0) plus
  parallel other-family reviewers with fresh context; a round with no judged reviewer is `unjudged`, never clean.

### Supervisor

```text
main -> explore -> plan -> parallel leaves -> review -> land
```

- Ownership: `../SKILL.md` → Handoff contract. Run state: `claude-code agents dashboard --tree` and
  `agents status`; proof an agent ran is its dispatch record (`route`, `plan.hops`, `status`).

### Goroutines DAG, plan, and tournament

- Single-agent goroutines (`run_goroutines` MCP tool or `claude-code agents codemode --goroutines`): run independent
  scripts, MCP tool calls, codegraph slices, or direct prompts concurrently in Go goroutines with `after` dependencies
  and live `owns` file locks inside one agent without subagent cold-start or worktree overhead.
- Multi-brief goroutines (`claude-code agents dispatch --mode goroutines --brief <file>...`): schedule briefs
  barrier-free across bounded slots by critical-path depth as `after` dependencies and live `owns` locks clear, landing
  completed writable patches incrementally so downstream briefs start from the updated collector tip. The combined edits
  end up uncommitted in your folder (or under a named ref when a file there has your own changes). Prefer this over one
  `--runner pi --mode fan-out` prompt when you can name the parts yourself: it skips the coordinator.
- Ordered plan: `claude-code plan run <plan>` ([SKILL.md](../SKILL.md) → Phase 2).
- Tournament: measure a baseline, send the same brief to each candidate route in its own lane, then measure the
  results. A tie is not a win. Keep the losing lanes for the owner's decision; land the winner's lane.

### Not used

Peer-to-peer agent debate (refute and re-derive are one-way and blind); unbounded retry loops without explicit exit
criteria (doc-configured `loop:` bounds rounds with `max_iter`, `until`, and `unchanged`); saved script workflows
outside the typed stages.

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
