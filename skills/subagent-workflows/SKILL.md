---
name: subagent-workflows
description: >-
  Run multi-agent work end to end: shape selection (fan-out, lanes, waves, tournament), briefs, dispatch, fan-in
  and hand-back. Use for "fan this out", "dispatch agents", "write a brief", "which agent", "run the plan", or
  documenting package contracts and subtree blueprints.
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
| Plan waves | the plan file's task lines (`claude-code plan ready <plan>`) | the steps are known up front |
| Typed workflow | a workflow skill's stage blocks (`internal/flow/workflow`) | typed stages, including a fan-out step |

## Leaf types

| Leaf | Role |
| --- | --- |
| `Implementer` | Writes owned files in one lane; verifies with build, vet, `graph check` and a live check. |
| `Researcher` | Read-only scout: symbols, call graphs, layer boundaries and prior art with `[file:symbol]` cites. |
| `Plan` | Design in the `docs/templates/plan.md` shape with YAML task blocks. |
| `Reviewer` | Fresh-context review of a diff or plan; `SHIP`, `FIX REQUIRED` or `BLOCK` with cited findings. |
| `claude`, `codex`, `copilot`, `gemini`, `opencode` | External agents started by `claude-code agents dispatch`. |

`pi` is a runner, never an agent (`--runner pi`). Which agent for which job:
[agents-and-models.md](references/agents-and-models.md). `claude-code agents dispatch [flags] -- <task>` resolves a
route, binds abilities, runs the task under the supervisor and writes its record; `--dry-run` runs nothing. Flags:
[agent-verbs.md](references/agent-verbs.md); records and supervision: [agent-runtime.md](references/agent-runtime.md).

## Workflow

### Phase 0: intake and execution mode

Run Core directives 1–2 first. `graph split` waves are import levels (`intra_wave_edges: 0`); `graph overlaps
--tasks <file|->` finds tasks whose files import or call each other, so they go in later waves or one lane.

| Shape | Do |
| --- | --- |
| Single leaf · parallel fan-out | One dispatch per disjoint part ([prompts.md](references/prompts.md)) |
| Which agent, model, route | [agents-and-models.md](references/agents-and-models.md) |
| Same question, many angles · other route | Separate leaves; routes: [cost-routing.md](references/cost-routing.md) |
| Sequential plan · tournament | [patterns.md](references/patterns.md) |
| A plan's waves | `plan ready` per wave; [lane-orchestrator.md](references/lane-orchestrator.md) |
| Records, events, messages, live sessions | [agent-runtime.md](references/agent-runtime.md) |
| Route keys, abilities | [dispatch-policy-details.md](references/dispatch-policy-details.md) |

### Phase 1: prepare — Handoff contract

Split until files would overlap or one leaf would depend on another's result. Field rules, templates and report
format: [prompts.md](references/prompts.md) → Handoff contract details.

- **Brief (in) and Report (out):** a cold-start brief with goal, owned paths, context, what is ruled out, the done
  check and the report format; the report is a `Handback` JSON object ending with an `UNFIXED:` line. Reviewers get
  the diff and the spec, never the author's own report.
- **Ownership:** one writer per file, split by directory; leaves stay terminal; shared root files (`go.mod`,
  `Makefile`, `CLAUDE.md`, `README.md`, `internal/cli/root.go`) stay with the main session.

### Phase 2: dispatch — concurrency and owner layer

- **Concurrency:** start every part of a ready wave together and refill on each hand-back. A workflow `kind: fan_out`
  step runs up to `max_parallel` workers (default 5) and checks before starting that writing workers' `owns` and
  workdirs do not overlap.
- **One lane per task:** each writing leaf works in its own linked worktree (`rules/workflow-tree.md` → Worktree
  Lanes). Reviewers come from a model family other than the author's: `claude-code review loop`.
- **Owner layer:** a contract (`internal/dispatch/contract`) records the unit, its owned paths, limits and holders;
  only the owning session closes it, never the dispatch's own hand-back
  ([lane-orchestrator.md](references/lane-orchestrator.md) → Owner layer).
- **Coordination:** `claude-code coord claims add|ls` records and lists advisory claims; tell a live holder about
  an overlap with `coord msg @<agent> "<text>" --from <you>`.

### Phase 3: integrate & Phase 4: finish

- **Fan-in:** read each lane's diff, the callers of removed code, ownership and the seams between leaves. Send gaps
  to a still-running owner; a cut-off leaf's work is continued from its files, not re-sent unchanged.
- **Check every return yourself:** record fields, the diff within owned paths, and one claim re-run
  ([prompts.md](references/prompts.md) → Checking a return). Findings go straight back to fixing.
- **Review and land:** `claude-code review loop --base <b> --head <h> --author-family <f>` on the lane diff, then the
  lane landing in `rules/workflow-tree.md`; tick the plan task with its commit.

## Shared tree

Keep the main shell at the repository root and use absolute paths. Inspect a lane explicitly:
`git -C <lane> status --short` and `git -C <lane> diff <base> -- <owned paths>`, never the main checkout's diff.
Unit files for several leaves in one file: [lane-orchestrator.md](references/lane-orchestrator.md) → Unit files.

## Gotchas

- Decide the owner before gathering evidence; an unowned task gets edited twice.
- Keep explicit agent and model choices: the planner never substitutes a typed model; a swap misreports what ran.
- Most leaves fail: the brief or the plan is wrong; fix it before sending more.
- An unowned edit is a finding: remove only hunks proven to be the leaf's, so earlier edits survive.
- A missing credential or route ends the dispatch `failed` (error kind `auth`) or prints `no route`: report it with
  the command that shows why (`claude-code doctor`, `claude-code gateway resolve <agent>`).
- `partial_output` never means success; only status `ok` with an `answer` does.
