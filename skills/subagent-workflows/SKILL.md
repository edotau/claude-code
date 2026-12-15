---
name: subagent-workflows
description: >-
  Orchestrate multi-agent work (fan-out, lanes, waves, tournament): briefs, dispatch, fan-in, hand-back, and git
  worktree lanes (create, stack, readiness gate, merge train, receipts, sweep). Use for fanning out tasks,
  dispatching agents, running plans, choosing agent shapes, or creating, landing, or cleaning worktree lanes.
schema: 1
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
  scope: harness
  paths:
    - "internal/core/subagents/**"
    - "internal/dispatch/**"
    - "internal/driver/**"
    - "internal/workflow/**"
    - "internal/tools/gitx/**"
    - "agents/**"
    - "skills/subagent-workflows/**"
  version: "2.1.0"
---

# Subagent Workflows

## Execution mode: subagent

The main session is the one orchestration layer: it plans, dispatches, checks every return and integrates. Leaves are
terminal; a worker on a large partition may start read-only scouts. The agent file (`agents/*.md`) says who, the
brief's method skill says how, this skill says when and in what order, [patterns.md](references/patterns.md) which
shape.

## Core directives

Every request that reaches dispatch runs these four in order. Go computes what it can (`claude-code graph split`,
`graph overlaps`, `plan ready`); the model fills only the judgment fields.

1. **Gather first.** Map touched directories and importers (interface, invariants, side effects as `[file:symbol]` or
   `None`: [package-contracts.md](references/package-contracts.md)). Run `claude-code graph impact <target> --with-notes`
   and `claude-code memory recall <terms> --path <dir>`. For behavioural changes, check prior art and docs
   (`skills/web-explorer/SKILL.md`, cited by URL; "nothing found" counts). Include both in the plan and briefs.
2. **Classify the ask** (`skills/problem-solving/SKILL.md`): a question gets findings and a recommendation, no edits;
   a plan request gets the plan only; a reworded or corrected ask is restated before any edit.
3. **Execution strategy selection.** The higher matching row wins (tiers: `docs/reference/workflow.md` → Scope tiers):

   | Class | Signal | Strategy | Leaves · lanes |
   | --- | --- | --- | --- |
   | Trivial | one line or one rename | Direct in the current checkout | 0 · 0 |
   | Low | one directory or ≤ 5 files in one package | Direct, or one lane | 0–1 · 1 |
   | Medium | 2+ directories, > 5 files, or 2–3 packages | Fan-out, one leaf per disjoint part | 2–5 · one each |
   | High | 4+ packages or cross-subsystem | Plan first, then wave-dispatched lanes | per wave |
   | Epic | several sessions or an architecture change | Dated plan; classify each wave again | per wave |

   Parts come from `claude-code graph split <path>... --by dir|level|layer`. **Worker flow** for a large part: map
   deepest first (skip test/non-code dirs); scout read-only per chunk (`claude-code graph chunks <path>`) in parallel;
   pass child summaries to parent scouts; edit owned files in the lane; return the hand-back and any failed scouts.
4. **Verify contracts.** On each return and once at the end, re-read every contract or blueprint written and check
   each `[file:symbol]` citation (`claude-code graph symbol <name>`), each relative link and each verify command
   against the tree. Ad-hoc work ticks a plan task with `claude-code plan tick <plan> <id> --sha <commit>`.

## Who holds the plan

| Shape | The plan lives in | Use when |
| --- | --- | --- |
| Subagent / skill | the main session, turn by turn | the next step depends on what the last one found |
| Plan waves | plan task lines (`claude-code plan run <plan>`) | steps are known up front |
| Typed workflow | `SKILL.md` stages or `internal/workflow` | `Goroutines`/`Parallel`/`DAG`/`ConcurrentAgent` + `loop:` |

Use `claude-code agents dispatch` (`--brief`, `--wave`, `--mode goroutines|fan-out|tournament|loop`, `--max-iter`, `--until`,
`--loop-timeout`, `--fanout-timeout`, `--policy`, `--min-success`, `--provider-slots`, `--role`,
`--ability code_mode|code_only`, `--format text|json|stream`) for typed Go runs (auto-format/lint on finish). Multiple
`--brief` flags without `--wave` default to `--mode goroutines` (barrier-free slot scheduling on `after` and `owns`; pass
`--mode fan-out` or `--wave` for explicit wave barriers). Single-agent series of independent shell/tool steps execute
in-process via `run_goroutines` (`mods/dag-flow` + `<dag-execution>` prompt hint) without subagent spawn overhead. Also
use `claude-code workflow builtins|inspect|run|eval <skill>` (builtins `graph.*`, `lane.*`, `plan.*`, `review.*`, `web.*`,
`memory.*`, `browser.*`, `analyze.*`, shared `memo.Store` + COW `WorkingMemory`), and `claude-code agents tail [-f]`.

## Leaf types

| Leaf | Role |
| --- | --- |
| `claude` | General-purpose worker (`agents/claude.md`), used in place of the host's `general-purpose` type. |
| `Plan` | Plan in the `docs/templates/plan.md` shape (`agents/Plan.md`); only while the main session is busy. |
| `Implementer` | Writes owned files in one lane; build, vet, `graph check` and a live check: `copilot`, `opencode`. |
| `Researcher` | Read-only scout: symbols, call graphs, layer boundaries and prior art, cited: `gemini`. |
| `Reviewer` | Fresh-context review of a diff or plan; `SHIP`, `FIX REQUIRED` or `BLOCK`: `codex`. |

`pi` is a runner, never an agent (`--runner pi`). [Choose and dispatch an agent](references/agent-verbs.md), then
use the [runtime reference](references/agent-runtime.md) to interpret its record.

## Workflow

### Phase 0: intake and execution mode

Run Core directives 1–2 first. `graph split` waves are import levels (`intra_wave_edges: 0`); `graph overlaps
--tasks <file|->` finds tasks whose files import or call each other, so they go in later waves or one lane.

| Shape | Do |
| --- | --- |
| Single leaf · parallel fan-out | One dispatch per disjoint part ([prompts.md](references/prompts.md)) |
| Which agent, model, route | [Agent selection and dispatch flags](references/agent-verbs.md#choose-an-agent) |
| Same question, many angles · other route | Separate leaves; choose each [route](references/agent-verbs.md#overlay) |
| Goroutines DAG · plan · tournament | [patterns.md](references/patterns.md) |
| A plan's tasks | `claude-code plan run <plan>`; [lane-orchestrator.md](references/lane-orchestrator.md) |
| Worktree lanes: create, seed, stack, gate, land, inspect, sweep | [worktrees.md](references/worktrees.md) |
| Records, events, messages, live sessions | [agent-runtime.md](references/agent-runtime.md) |
| Route keys, fallback, abilities, efficiency | [agent-verbs.md](references/agent-verbs.md#overlay) |
| Latency eval loop, levers, Anthropic vs Databricks wire matrix | [latency-optimization.md](references/latency-optimization.md) |
| Antigravity Orchestrator host · Google AI Ultra / Databricks quota rotation | [ultra-orchestrator.md](references/ultra-orchestrator.md) |

### Phase 1: prepare — Handoff contract

- **Brief & Report:** cold-start brief (goal, owned paths, context, exclusions, done check, `Handback` JSON +
  `UNFIXED:`). Reviewers get only the diff and spec, never the author's report ([prompts.md](references/prompts.md)).
- **Ownership:** one writer per file, split by directory; leaves stay terminal; root files (`go.mod`, `Makefile`,
  `CLAUDE.md`, `README.md`, `internal/cli/root.go`) stay with the main session.

### Phase 2: dispatch — plans, concurrency and owner layer

- **A plan's tasks:** `claude-code plan run <plan>` (a lane per task, verify gate, tick with the SHA, one end review,
  land; `--concurrency` default 2; `--dry-run` prints waves; stops before `plan archive`).
- **Concurrency (other fan-out):** `kind: fan_out` runs up to `max_parallel` (default 5) over disjoint `owns`. Tune with
  `--tier` and `--parallel-policy fail_fast` ([agent-verbs.md](references/agent-verbs.md#performance-and-route-efficiency),
  [latency-optimization.md](references/latency-optimization.md)).
- **Databricks pool:** when the prompt names Databricks (or for standing subagent fan-out in a first-party session),
  dispatch via `claude-code agents dispatch --pool databricks` so every leaf uses `/serving-endpoints` (never AI
  Gateway or first-party pins). Confirm with `gateway resolve <agent> --pool databricks`; cap wide waves with
  `--provider-slots databricks=2`.
- **Owner layer:** a contract (`internal/dispatch/contract`) records the unit, owned paths, limits, and holders; only
  the owning session closes it, never the dispatch's hand-back ([lane-orchestrator.md](references/lane-orchestrator.md)).
- **Coordination:** `claude-code agents claims --add|--ls` manages advisory claims; notify live holders via
  `agents msg @<agent> "<text>" --from <you>`.

### Phase 3: integrate & Phase 4: finish

- **Fan-in:** read each lane's diff, the callers of removed code, ownership and the seams between leaves. Send gaps
  to a still-running owner; a cut-off leaf's work is continued from its files, not re-sent unchanged.
- **Check every return yourself:** record fields, the diff within owned paths, and one claim re-run
  ([prompts.md](references/prompts.md) → Checking a return). Findings go straight back to fixing.
- **Review and land (other fan-out):** `claude-code review run --base <b> --head <h> --author-family <f>`, then
  `worktree land --clean`. Past review round 3, only `CRITICAL` and concrete bugs block; the rest goes to
  `memory/techdebt/`.

## Shared tree

Keep the main shell at the repo root with absolute paths; inspect lanes via `git -C <lane> status --short` and
`git -C <lane> diff <base> -- <owned paths>` (unit files: [lane-orchestrator.md](references/lane-orchestrator.md)).

## Gotchas

- Decide the owner before gathering evidence; keep explicit agent/model choices (never swap silently).
- Most leaves fail: the brief or plan is wrong; fix it before sending more. Unowned edits: revert only leaf hunks.
- Missing credential/route fails with `auth` or `no route`: diagnose via `claude-code doctor` or `gateway resolve`.
- `partial_output` never means success; only status `ok` with an `answer` does.
