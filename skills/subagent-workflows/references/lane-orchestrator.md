# Lane Orchestrator

Many leaf-sized tasks group into waves of disjoint files. The main session owns the plan, dispatch, fan-in and
commits; a lane is one task's linked git worktree (`docs/reference/workflow.md` → Worktree Lanes). Leaf types and
dispatch: `../SKILL.md` → Leaf types. Keep leaves terminal.

## Lane plan

The plan is a dated file in the plans directory (`claude-code paths plans`), in the `docs/templates/plan.md` shape.
Each task is a checkbox line, `- [ ] <id> — <title>`, followed by a fenced `yaml` block that `internal/workflow/plan`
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

- `claude-code plan ready <plan>` lists tasks whose dependencies are done, in declaration order: that is the wave.
- Mark a task in progress as you send it: `claude-code plan tick <plan> <id>`. Send every ready, disjoint task
  together, each with a complete brief per [prompts.md](prompts.md).
- Confirm each return as it arrives: read the diff (changed files within `owns`), re-run one claim and the task's
  `verify`, then mark it done with `claude-code plan tick <plan> <id> --sha <lane commit>`. A return that fails stays
  open with the reason named; never save the marks for the end of the run.
- A task decided against is struck with its reason: `plan tick <plan> <id> --strike "<why>"`.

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

## Wave loop

The main session plans waves, dispatches, decides and integrates:

1. **Partition:** `claude-code graph split <path>...` (waves are import levels; `--by dir|level|layer`); its parts
   become the plan's tasks.
2. Dispatch each ready task when its dependencies and owned files are free; refill after every hand-back. Leaves run
   static checks (`go build`, `go vet`, `claude-code graph check`) and return the typed hand-back.
3. Review each lane (`claude-code review run`), land it (`docs/reference/workflow.md`), then start the next wave from the
   head that contains it.
4. Act on routine decisions and record them as `DECISION:` lines.
5. Give briefs verified context and a line budget. A leaf leaves production files another leaf owns alone and
   reports the need instead.

## Dispatch table

Write it before the first dispatch of a multi-part request (after its dated plan), re-check it on every hand-back
and every new user message (merge new asks into it; never serve requests in arrival order), and dispatch every
ready row in one message.

| Task | Owns | After | Agent |
| --- | --- | --- | --- |
| A: fix flag parse | `internal/cli/args.go` | none | claude |
| B: fix flag help | `internal/cli/args.go` | A (queue 2 of 2) | claude (after A) |
| C: add retry | `internal/net/retry.go` | none | codex |
| D: `claude-code review run` | lane diffs A–C | A–C done | other families |
| E: land + fixes | landed packages | D clean | main session |

- **Hot file:** when 2+ queued tasks own one file, first dispatch a split (extract by function into a new file in the
  same package, behaviour unchanged) so they run in parallel; if not worth it, show that file's queue and length.
- **File queue:** past 2 queued items on one file, start a second leaf on a different file instead of a third item.
- **Know what leaves hold:** every report lists the files actually changed; while a leaf runs,
  `git -C <lane> status --short`, `claude-code agents claims --ls` and `claude-code agents dashboard --tree`
  show what is dirty, who claims it and what is running.
- **Checks occupy the tree, not the dispatcher:** while a long build or live check runs, keep dispatching reads and
  work in other lanes; hold only the commits.
- **Scouts** run beside edit work; a research scout uses `skills/web-explorer/SKILL.md` for prior art and docs.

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

- **Normal:** dispatch disjoint leaves, check each return, review, land, tick.
- **Failure:** report a failed or cut-off leaf (dispatch id, lane, files, where it stopped) and send the rest as a
  narrower task, or continue it from its files.
