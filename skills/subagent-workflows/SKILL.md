---
name: subagent-workflows
description: >-
  Run multi-agent work end to end: shape selection (fan-out, lanes, waves, tournament), briefs, dispatch, fan-in
  and hand-back. Use for "fan this out", "dispatch agents", "write a brief", "which agent", "run the plan",
  "fix failing tests", or documenting package contracts and subtree blueprints.
metadata:
  scope: harness
  paths: "internal/agent/**, agents/**"
---

# Subagent Workflows

## Execution mode: subagent

Dispatch, roster and labels: `CLAUDE.md` guideline 3; leaves are terminal (a Large-class worker's read-only scouts
excepted, Core directives 3), so the main session is the one orchestration layer. Agent file = who
(`rules/agent.md`), brief's `Method:` skill = how, this skill = when and in what order,
[patterns.md](references/patterns.md) = which shape.

## Core directives

Every request that reaches dispatch runs these four in order; Go fills what it can decide
(`claude-code plan partition --format json`), the model only the judgment fields.

1. **Gather first.** Map each directory the change touches and each directory importing it as a `subtree_index`
   entry: `interface` (what other code calls), `invariants` (what it guarantees), `side_effects` (files, processes,
   network or state it changes), each item `[file:symbol]` or `["None"]`
   ([package-contracts.md](references/package-contracts.md)). Read the blueprints, `docs/INDEX.md` and the owning
   rules; for a change to how code works, survey existing approaches and library docs on the web
   (`skills/web-explorer/SKILL.md`), cited by URL ("nothing found" is a result). Both go into the plan and every brief.
2. **Classify the ask** (`skills/problem-solving/SKILL.md` → Step 0): a question or discussion gets findings and a
   recommendation, no edits; a plan request gets the plan only; a reworded or corrected ask is restated and
   confirmed before any edit; a delete, overwrite, revert, push or install waits for an explicit yes.
3. **Execution strategy selection.** The higher matching row wins:

   | Class | Signal | Strategy | Leaves · worktrees |
   | --- | --- | --- | --- |
   | Trivial | 1–2 lines, one file (the session's call; Go reports Small) | Direct in the current lane | 0 · 1 |
   | Small | ≤ 5 files in one directory or package | Direct root execution | 0 · 1 |
   | Medium | 2–5 code directories, > 5 files or 2–3 packages | Fan-out, one leaf per disjoint partition | 2–5 · one each |
   | Large | > 5 code directories or 4+ packages | Swarm: 3–5 partition roots, each a worker running the flow below | 3–5 workers · one each |
   | Epic | multi-session or architectural | Plan first (R18); classify each wave again | per wave |

   Partition roots: nodes at depth 1; fewer than 3, go one deeper (max 3); more than 5, the 3–4 largest branches
   alone and the rest as one partition. **Worker flow:** map the partition deepest first, skipping test-only and
   non-code directories; scout read-only, one scout per ~1,500-line chunk cut at top-level definitions, in parallel;
   pass each child's summary into its parent's scout; edit the owned files in the worker's own worktree with static
   checks only; return the typed hand-back with `subtree_index`, recording a failed scout or child with its reason.
   A worker may dispatch read-only scouts; scouts stay terminal.
4. **Verify contracts.** On each return and once at the end, re-read every contract or blueprint written and check
   each citation, link and verify target against the code (`waves.VerifyContracts`); an empty `subtree_index` is
   noted on the hand-back. A confirmed return is marked DONE with its hash at once (R1).

## Who holds the plan

| Shape | The plan lives in | Use when |
| --- | --- | --- |
| Subagent / skill | Claude, turn by turn | the next step depends on what the last one found |
| Plan waves (`agents dispatch --waves`) | the plan file | the steps are known up front and run in waves |
| Typed pipeline (`agents dispatch <pipeline.json>`) | the pipeline JSON file | typed stages run sequentially in one lane, with read-only fan-out |

## Leaf types

Shell `agents dispatch` belongs in a carried dispatch, dependency wave (`agents dispatch --waves`) or requested script
(`rules/agent.md`). Saved JS workflows are not supported.

| Leaf | Role |
| --- | --- |
| `claude` | Code leaf: Pi first; Sonnet in-context on Pi refusal. |
| `Explore` · `Plan` | Scoped scan (Codebase Context Brief) · Design in `docs/templates/plan.md` form. |
| `general-purpose` · `web-fetch` | Built-in work when no named role fits · Host page fetch (else `general-purpose`). |
| `codex`, `copilot`, `gemini`, `opencode` | External work through a Haiku relay running its prescribed ask. |
| `coworker` | Pi in code mode through a Haiku relay; raw tool output, rtk off. |
| `claude-code-guide` · `statusline-setup` | Host guidance on Claude Code/SDK/API · Host status-line configuration. |

Relays report the inner `ask: ran on` receipt and verdict; their Haiku wrapper is not the work model. Print a leaf's
description prefix with `claude-code agents label <type> [--model m] [--profile p] --task FILE`. Model by job: R6 and
R24; Opus or higher only for security/guard design, architecture and judgment calls; planning inherits the session
model; `fable` only for two large designs at once. Root pins and per-call flags select external execution; never
overwrite another machine's pins.

### Carried dispatch

Policy and carried command: `rules/agent.md` → Carried asks; Pi uses plain asks, never `--carry`.
Relays wait with `claude-code agents wait <id>` per `internal/assets/agent/relay.tmpl` → Procedure step 3;
slash commands use `agents result -f <id>`. Role selection: [agent-verbs.md](references/agent-verbs.md).

**Default leaf route:** a `claude` code leaf with no `Agent:` line tries Pi first and falls back in-context on Pi
refusal (reporting both on `Ran on:`); review, docs and gate leaves stay in-context. `coworker` runs Pi in code
mode (`Codemode: off` routes back to `claude` with `Runner: pi`). Briefs needing Agent/skills/MCP set `Agent: in-context`.

### External relay contract

Relay agents run the procedure, waits and receipt rules rendered from `internal/assets/agent/relay.tmpl`; never
silently substitute an agent or manufacture a receipt. Hook gates: `docs/reference/hook-details.md` and
`docs/reference/hook-details-state.md`.

## Workflow

### Phase 0: intake and execution mode

Run Core directives 1–2 first (map plus web survey, or "nothing found"). `claude-code plan partition <path>...`
cuts dependency-minimized disjoint partitions via the incremental codegraph (isolating high-fan-in hubs into Wave 1
and injecting external caller context into leaf briefs; `--by-dir` falls back to directory depth; `--run "<task>"`
dispatches; `--plan <file>` orders waves across indirect blast-radius overlaps, with `--group-indirect` to merge lanes;
`--contract` scopes `Owns:` to package `README.md` files: [package-contracts.md](references/package-contracts.md);
tiers: `rules/workflow-tree.md` → Scope tiers).

| Shape | Do |
| --- | --- |
| Single leaf · parallel fan-out | `Agent` call(s) with disjoint `Owns:` ([prompts.md](references/prompts.md)) |
| Which agent, model, workspace | [agents-and-models.md](references/agents-and-models.md) |
| Same question, many angles · fallback | Separate leaves; routes: [cost-routing.md](references/cost-routing.md) |
| Sequential plan · tournament | [patterns.md](references/patterns.md) |
| A plan's waves, observed | `agents dispatch --waves`; lifecycle: [agent-verbs.md](references/agent-verbs.md) |
| Many leaf-sized tasks · wave table | [lane-orchestrator.md](references/lane-orchestrator.md) |
| Model precedence, messages, proxy routes, config parity, Pi packages | [agent-runtime.md](references/agent-runtime.md) |
| Overlay env, relaunch and replay policy | [dispatch-policy-details.md](references/dispatch-policy-details.md) |
| Fleet scan | Carried `copilot` ask with an explicitly requested fleet task; verify the returned diff |

### Phase 1: prepare — Handoff contract

Split until files would overlap or one leaf must wait on another's result. Full field rules, templates and report
format: [prompts.md](references/prompts.md) → Handoff contract details.

- **Brief (in) and Report (out):** render the cold-start brief with `claude-code agents brief --task F --own P…`
  (`agents diff --verify <id>` checks `Owned:`); route-specific fields, reviewer context restrictions (`--context`;
  keep session history in main and never attach author self-reports) and report/scratch rules are in
  [prompts.md](references/prompts.md) → Handoff contract details. Put `model` in `--overlay`, not `Model:`
  (`rules/agent.md`). Use the renderer's reporting footer unchanged; typed returns follow its emitted schema.
- **Ownership:** one writer per file; leaves stay terminal; commit authority: `rules/workflow-tree.md` →
  Worktrees.

### Phase 2: dispatch — Concurrency, Dispatch workflow (R32) and Owner layer

- **Concurrency:** machine/account slots (`docs/reference/hook-details-state.md` → Event mechanics) and nested dispatch
  caps (`rules/agent.md` → Caps) bound fan-out. Dispatch every unblocked task and refill on each hand-back, spread
  evenly across providers, profiles (R20) and vendor CLIs.
- **Dispatch workflow (R32):** one lane per task; tree selection, lane gate and landing in
  `rules/workflow-tree.md` → Worktrees; validation in `rules/testing-guidelines.md` → Several
  worktrees. Pi/external agents implement and fix; Claude verifies cheap checks; main integrates. Reviewer family
  differs from author's (R6); review loop: `rules/quality.md` → Completion.
- **Owner layer (the contract):** `contract` on `agents dispatch --brief` defines `unit`, `kind`, `limits`,
  `role: owner|fleet` and `parent`. Wave loop, dispatch table and hot-file splitting:
  [lane-orchestrator.md](references/lane-orchestrator.md).
- **Tests:** `rules/testing-guidelines.md`. Use implementer for small repairs or carried `copilot` ask with
  TEST and exact failing names; main owns the live check.

### Phase 3: integrate & Phase 4: finish

- **Fan-in:** inspect each lane's diff, removed-code callers, ownership and seams.
- **Lane gate, land (test once):** `rules/workflow-tree.md` → Worktrees; the review loop is
  `rules/quality.md` → Completion, the one test run `testing-guidelines.md` → Land test.
- Send gaps to a still-running owner; never relaunch a user-stopped leaf; budget-ended work: R34. Plan ticks/strikes:
  R1, R2.

## Shared tree

Keep the main shell at the repo root and use absolute paths
(`skills/using-git-worktrees/references/shared-checkout.md`).
Fix only owned files with `agents format --path <files>`; inspect the reported lane explicitly with
`git -C <lane> status --short` and `git -C <lane> diff <base> -- <owned-paths>` (never main's unqualified diff).
Worktree unit files (`<file>_<task>.go`, folded before merge):
[lane-orchestrator.md](references/lane-orchestrator.md) → Unit files.

## Gotchas

- Decide the owner before gathering evidence; an unowned task gets edited twice.
- Preserve explicit agent/model choices unless authorized; a silent swap misreports what ran (R8).
- Most leaves fail: stop and tell the owner; the brief or plan is wrong.
- Unowned edit: report it; remove only hunks proven to be the leaf's, so pre-existing edits survive.
- Block on a leaf: report the refusal; guard policy: `rules/hooks.md` → `safety-scan`.
- Missing credential or route: report BLOCKED with the fix command; no silent in-context substitution.
- Quota pressure: preserve model choice; fallback: [cost-routing.md](references/cost-routing.md).
