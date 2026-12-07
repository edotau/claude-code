---
name: subagent-workflows
description: >-
  Orchestrate multi-agent work (fan-out, lanes, waves, tournament): briefs, dispatch, fan-in, and hand-back. Use for
  fanning out tasks, dispatching agents, running plans, or choosing agent shapes.
schema: 1
metadata:
  scope: harness
  paths:
    - "internal/core/subagents/**"
    - "internal/dispatch/**"
    - "internal/driver/**"
    - "internal/flow/**"
    - "agents/**"
    - "skills/subagent-workflows/**"
  version: "2.0.0"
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

1. **Gather first.** Map each directory the change touches and each directory that imports it: what other code calls
   (interface), what it guarantees (invariants), what it changes outside itself (side effects), each item cited as
   `[file:symbol]` or `None` ([package-contracts.md](references/package-contracts.md)). Use
   `claude-code graph impact <target> --with-notes` for the blast radius and the memory notes that cite it, and
   `claude-code memory recall <terms> --path <dir>` for earlier decisions. For a change to how code works, survey
   existing approaches and library docs (`skills/web-explorer/SKILL.md`), cited by URL; "nothing found" is a result.
   Both go into the plan and into every brief.
2. **Classify the ask** (`skills/problem-solving/SKILL.md`): a question gets findings and a recommendation, no edits;
   a plan request gets the plan only; a reworded or corrected ask is restated before any edit.
3. **Execution strategy selection.** The higher matching row wins (tiers: `rules/workflow-tree.md` → Scope tiers):

   | Class | Signal | Strategy | Leaves · lanes |
   | --- | --- | --- | --- |
   | Trivial | one line or one rename | Direct in the current checkout | 0 · 0 |
   | Low | one directory or ≤ 5 files in one package | Direct, or one lane | 0–1 · 1 |
   | Medium | 2+ directories, > 5 files, or 2–3 packages | Fan-out, one leaf per disjoint part | 2–5 · one each |
   | High | 4+ packages or cross-subsystem | Plan first, then wave-dispatched lanes | per wave |
   | Epic | several sessions or an architecture change | Dated plan; classify each wave again | per wave |

   Parts come from `claude-code graph split <path>... --by dir|level|layer`. **Worker flow** for a large part: map it
   deepest first, skipping test-only and non-code directories; scout read-only, one scout per chunk from
   `claude-code graph chunks <path>` (cut at declaration boundaries), in parallel; pass each child's summary into its
   parent's scout; edit the owned files in the worker's own lane; return the hand-back with the index entries,
   recording a failed scout or child with its reason.
4. **Verify contracts.** On each return and once at the end, re-read every contract or blueprint written and check
   each `[file:symbol]` citation (`claude-code graph symbol <name>`), each relative link and each verify command
   against the tree. A confirmed plan task is ticked at once: `claude-code plan tick <plan> <id> --sha <commit>`.

## Who holds the plan

| Shape | The plan lives in | Use when |
| --- | --- | --- |
| Subagent / skill | the main session, turn by turn | the next step depends on what the last one found |
| Plan waves | plan task lines (`claude-code plan ready <plan>`) | steps are known up front |
| Typed workflow | `SKILL.md` stages or `internal/flow/workflow` | `Sequential`/`Parallel`/`DAG` + `loop:` + `fan_out` |

Use `claude-code agents dispatch [--brief <f>]... [--wave <a,b>]... [--mode fan-out|tournament]
[--policy fail-fast|collect-all|best-effort] [--min-success N] [--provider-slots databricks=2] [--role <name>]
[--format text|json|stream]` for typed Go fan-out, multi-wave, quorum, and tournament runs (with automatic roster
defaults and single-pass consolidation), `claude-code workflow builtins|inspect|run|eval <skill> [--var k=v]
[--parallel-policy all|fail_fast|best_effort] [--concurrency N] [--format stream --text-only --buffer-size N
--flush-interval D] [--timeout D] [--auto-memory] [--session ID]` (Go builtins: `graph.*`, `lane.*`, `plan.*`,
`review.*`; tools: `web.*`, `memory.*`, `browser.*`, `analyze.*`; shared `memo.Store` + COW `WorkingMemory`), and
`claude-code agents tail [-f] [--text-only] [--tools] <id>` for live logs.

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
| Sequential plan · tournament | [patterns.md](references/patterns.md) |
| A plan's waves | `plan ready` per wave; [lane-orchestrator.md](references/lane-orchestrator.md) |
| Records, events, messages, live sessions | [agent-runtime.md](references/agent-runtime.md) |
| Route keys, fallback, abilities, efficiency | [agent-verbs.md](references/agent-verbs.md#overlay) |

### Phase 1: prepare — Handoff contract

Split until files would overlap or one leaf would depend on another's result. Field rules, templates and report
format: [prompts.md](references/prompts.md) → Handoff contract details.

- **Brief (in) and Report (out):** a cold-start brief with goal, owned paths, context, what is ruled out, the done
  check and the report format; the report is a `Handback` JSON object ending with an `UNFIXED:` line. Reviewers get
  the diff and the spec, never the author's own report.
- **Ownership:** one writer per file, split by directory; leaves stay terminal; shared root files (`go.mod`,
  `Makefile`, `CLAUDE.md`, `README.md`, `internal/cli/root.go`) stay with the main session.

### Phase 2: dispatch — concurrency and owner layer

- **Concurrency & efficiency:** start every part of a ready wave together and refill on each hand-back. A workflow
  `kind: fan_out` step runs up to `max_parallel` workers (default 5), verifies disjoint `owns`/workdirs before starting,
  and isolates working memory per slice via COW `SessionForker`. Right-size `--tier`, batch small read-only asks, and
  prefer `--parallel-policy fail_fast` when one failure invalidates siblings ([agent-verbs.md](references/agent-verbs.md#performance-and-route-efficiency)).
- **Databricks arm / pool / models:** whenever the prompt names the Databricks arm, Databricks pool, or Databricks
  models (or for standing subagent fan-out in a first-party session), dispatch via
  `claude-code agents dispatch --pool databricks` (not bare `Agent` leaves) so every leaf uses a model served on
  Databricks `/serving-endpoints` (never AI Gateway or first-party pins). Confirm the resolved serving-endpoint model
  with `claude-code gateway resolve <agent> --pool databricks` and cap workspace fan-out with
  `--provider-slots databricks=2` when launching wide waves.
- **One lane per task:** each writing leaf works in its own linked worktree (`rules/workflow-tree.md` → Worktree
  Lanes). Reviewers come from a model family other than the author's: `claude-code review run`.
- **Owner layer:** a contract (`internal/dispatch/contract`) records the unit, its owned paths, limits and holders;
  only the owning session closes it, never the dispatch's own hand-back
  ([lane-orchestrator.md](references/lane-orchestrator.md) → Owner layer).
- **Coordination:** `claude-code agents claims --add|--ls` records and lists advisory claims; tell a live holder about
  an overlap with `agents msg @<agent> "<text>" --from <you>`.

### Phase 3: integrate & Phase 4: finish

- **Fan-in:** read each lane's diff, the callers of removed code, ownership and the seams between leaves. Send gaps
  to a still-running owner; a cut-off leaf's work is continued from its files, not re-sent unchanged.
- **Check every return yourself:** record fields, the diff within owned paths, and one claim re-run
  ([prompts.md](references/prompts.md) → Checking a return). Findings go straight back to fixing.
- **Review and land:** `claude-code review run --base <b> --head <h> --author-family <f>` on the lane diff, then the
  lane landing in `rules/workflow-tree.md`; tick the plan task with its commit.

## Shared tree

Keep the main shell at the repo root with absolute paths; inspect lanes via `git -C <lane> status --short` and
`git -C <lane> diff <base> -- <owned paths>` (unit files: [lane-orchestrator.md](references/lane-orchestrator.md)).

## Gotchas

- Decide the owner before gathering evidence; keep explicit agent/model choices (never swap silently).
- Most leaves fail: the brief or plan is wrong; fix it before sending more. Unowned edits: revert only leaf hunks.
- Missing credential/route fails with `auth` or `no route`: diagnose via `claude-code doctor` or `gateway resolve`.
- `partial_output` never means success; only status `ok` with an `answer` does.
