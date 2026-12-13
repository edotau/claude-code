# Lane Orchestrator

Many leaf-sized tasks group into waves of disjoint files. The main session owns the plan, dispatch, fan-in and
commits; a lane is one task's linked git worktree (`docs/reference/workflow.md` → Worktree Lanes). Leaf types and
dispatch: `../SKILL.md` → Leaf types. Keep leaves terminal.

## Lane plan

The plan is a dated file in the plans directory (`claude-code paths plans`), in the `docs/templates/plan.md` shape.
Each task is a checkbox line, `- [ ] <id> — <title>`, followed by a fenced `yaml` block that `internal/dispatch/plan`
decodes strictly:

```yaml
owns:
  - internal/dispatch/exec/takeover.go
after: [exec-record]
route:
  agent: codex
  tier: standard
verify: go vet ./internal/dispatch/exec
```

- Each task names one verifiable outcome, its owned paths, its
  [route](agent-verbs.md#overlay) and its dependencies (`after`).
- One writer per file; a later wave owns overlapping work. Check with `claude-code graph overlaps --tasks <file>`.
- `claude-code plan lint` reports naming and index findings; it never fails on them.

## Dispatch and verify

`claude-code plan run <plan>` dispatches, verifies, ticks, reviews and lands a plan's tasks ([SKILL.md](../SKILL.md) →
Phase 2). A task decided against is struck with `plan tick <plan> <id> --strike "<why>"`.

## Owner layer (the contract)

`internal/dispatch/contract` records an agreement apart from any dispatch attempt: `scope` (`unit`, `kind` such as
`function`, `file` or `task`, `own`, `verify`, `report`), `limits` (the budgets), `holders` (dispatch ids) and an
optional `parent` with `children` for a fleet.

- States move `opened` → `working` → `verified` → `closed`, or to `failed` with a reason from any open state.
- `verified` stores the hand-back and the harness checks; `closed` is an owning-session act and is never inferred
  from the dispatch's own hand-back.
- A working contract may be reassigned to one replacement holder, keeping its identity.
- A fleet owner counts its children from their records, so a returned child counts as finished before the owner
  closes it.

The owner judges the evidence; a quick look does not replace executed checks. No CLI verb writes contracts yet.

## Partition and judgment

- **Partition:** `claude-code graph split <path>...` (waves are import levels; `--by dir|level|layer`); its parts
  become the plan's tasks.
- Act on routine decisions and record them as `DECISION:` lines. Give briefs verified context and a line budget; a
  leaf reports a need for another leaf's file instead of editing it.

## Running and watching

- Hot file (2+ queued tasks on one file): split it by function first, behaviour unchanged, or show its queue length.
- While a leaf runs: `git -C <lane> status --short`, `claude-code agents claims --ls`, `claude-code agents dashboard --tree`.
- Long builds and live checks hold the commits, not the dispatcher.

## Unit files (worktrees only)

Inside a lane, split work into units, not files, so leaves that touch one file still run in parallel. Everything
converges in the lane before it lands; the main checkout never sees a unit file.

- **New code goes in a unit file:** a leaf adding functions writes them to its own file beside the target,
  `<file>_<task>.go`. The dispatch table lists units, each owning its unit file.
- **Edits to existing code** still own the real file, one leaf per file.
- **Fold before landing:** one fold leaf moves each unit into its home file, deletes the unit files, and resolves two
  units changing the same code as a merge conflict, keeping both intents; give it every brief, not only the diffs.
- **Never commit a unit file.**

## Scenarios

- **Failure:** report a failed or cut-off leaf (dispatch id, lane, files, where it stopped) and send the rest as a
  narrower task, or continue it from its files.
