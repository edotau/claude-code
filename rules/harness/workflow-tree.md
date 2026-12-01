---
when: planning, dispatching waves, managing worktrees, or landing commits
scope: global
paths:
  - "internal/dev/worktree/**"
  - "internal/dev/plans/**"
  - "plans/**"
  - "skills/using-git-worktrees/**"
---
# Workflow and Worktrees

## Workflow

The pipeline for non-trivial work; dispatch follows `CLAUDE.md` guideline 3, brief and relay rules
`skills/subagent-workflows/SKILL.md`. Skip phases outside the requested scope, including commits for an edit-only task.
Phase 0 is the classification under Scope tiers; the Phases table covers Phases 1–10.

```text
0 CLASSIFY → 1 REVIEW → 2 INTEL → (3 RESEARCH + 4 PLAN, together) → [5 REFINE: when needed] → 6 DISPATCH → 7 LANE GATE → 8 LAND → 9 HEAD TEST → 10 CLEAN + PUSH
```

Terms used below:

- `R<n>` (R18, R20, …) is a numbered owner requirement in `rules/standards/standing-requirements.md`.
- The main session is the session the owner talks to; `main` in backticks is the git branch; the working branch is
  the branch the live checkout is on.
- A leaf is a dispatched subagent that does one task and dispatches no further; a Claude-type leaf is one whose
  Agent type is `claude`.
- `Phase W.k` in a plan is a task id, wave W and work item k; it is not a pipeline phase, so plan task `Phase 2.1`
  has nothing to do with Phase 2 (Intel). `safety-scan` is the Bash safety hook (`rules/harness/hooks.md`).
  `excluded` is the commit report's list of changes you did not make, staged or not, left untouched.
- Databricks arm: R20. Carried asks, Pi and the pi runner: `rules/harness/agent.md` → Client runner (Pi and carried asks).
  The relay types are the five Agent types that
  forward a task to another CLI: `codex`, `copilot`, `gemini`, `opencode`, `coworker` (`rules/harness/agent.md`).
- A lane is the linked git worktree one writer (a subagent, or the main session for its own edits) works in. The
  head is the tip of the working branch, where lanes land as commits and the head test runs. LAST-MILE is this
  file's section on the steps before a commit.

### Scope tiers (Phase 0: classify)

| Scope | Signal | Usual mode (`plan partition` computes it) and phases |
| --- | --- | --- |
| TRIVIAL | Single-line fix, typo, rename | direct (inline in the current thread, always in a lane); `go vet` + `claude-code agents lint <files>` only, then phases 8 and 9 when a commit is authorized |
| LOW | Anything smaller than MEDIUM: one directory, or `<= 5` files in one package | direct (inline in the current thread, always in a lane); phases 2 and 7 on the lane diff, then 8 and 9 when a commit is authorized |
| MEDIUM | 2+ directories that together hold `> 5` files, or that span 2–3 packages | swarm; phases 1, 2, 4 and 6–10, plus 3 and 5 when their rows apply |
| HIGH | Cross-module, `4+` packages | swarm; as MEDIUM |
| EPIC | Multi-session, architectural | swarm; HIGH's phases, one plan wave per session |

**Three choices, made differently.** The tier (the table's first column) picks which phases run. Its counts (files,
directories, packages) are the ones `plan partition` reports; the words (cross-module, architectural, multi-session) are
the session's judgment and can raise a tier, as can the session's choice to dispatch a partition on its own. The mode,
direct or swarm, is computed: `claude-code plan partition <path>...` prints it and, for a swarm, task lines
with disjoint `owns:`: swarm when the paths span more than one directory with more than 5 files or more than one
package. The first split is 3 to 5 partitions at most 3 levels below their common parent; one over 15 packages splits
again until every chunk covers at most 15; the `large: N packages; queued as C chunks in W waves` line under `mode:` is
informational, and JSON carries `chunks` and `waves`. `--run "<task>"` dispatches one leaf per chunk, a wave at a time
sized by the
in-flight cap (`wave i/n: k chunks` on stderr; a failed chunk is reported and later waves still run)
and waits (`--agent`, `--overlay` as on
`agents ask`: `skills/subagent-workflows/references/agent-verbs.md`, overlay keys `rules/harness/agent.md` → Overlay).
When the
computed mode is `direct`, `--run` dispatches nothing. This is the one statement of the rule; other files point here.
Whether edits go in git worktrees is a third, separate choice, made the same way for both modes: Worktrees below
decides it from `WORKTREE_MODE` (lanes by default).

### Phases

| Phase | Agent / command | Output | Gate |
| --- | --- | --- | --- |
| 1. Review (MEDIUM+) | `Plan`, or a carried `codex` ask | Refined Task Brief | READY / NEEDS CLARIFICATION |
| 2. Codebase intel | Scoped `Explore` leaves, or one carried `gemini` sweep | Codebase Context Brief | Structure, conventions, deps |
| 3. Research (only when the change adds a new utility, dependency or abstraction; runs beside Phase 4, and its findings join the plan before approval) | `gh search`, `skills/web-explorer/SKILL.md`, or a carried `gemini` ask | Prior art + library refs | ≥1 reference, or "nothing found" |
| 4. Plan (MEDIUM+) | `Plan` | Plan with task breakdown | User approval |
| 5. Refine (the session adds it when a brief would not stand alone) | `general-purpose` | Self-contained brief per sub-task | Cold-start test: a reader holding only the brief could do the task |
| 6. Dispatch | `skills/subagent-workflows/SKILL.md`; `claude-code worktree create` per Topology when Worktrees below allows lanes | Completed sub-tasks | Each leaf has handed back |
| 7. Lane gate | In each lane: build, vet, lint, then the review loop on the lane's diff, simplify in its round 1 (`rules/standards/quality.md` → Completion) | Review-clean lane | Ledger clean (`quality.md` → Completion); lanes merged into a collector get one review on the collector |
| 8. Land | `claude-code worktree land <lane>` | Lane commits on the head | Scoped gate and clean review ledger |
| 9. Head test | One queued run over everything landed (`rules/standards/testing-guidelines.md` → Head test) | Tested head | Green; a failure is fixed in new commits, never reverted |
| 10. Clean + push | Main session: `worktree clean`; a push only per `CLAUDE.md` hard rule 5 | Clean worktrees; origin updated when authorized | The newest head that passed; full build + `make audit` green before a push |

Leaves run no tests. Land runs build, vet, lint and changed-package tests on the rebased tree after review is clean.
Stop any leaf still running in the lane before landing.

- **1 Review** vets the request before code: checklist and verdicts `skills/evaluate-code/references/task-review.md`,
  agent choice `skills/subagent-workflows/references/cost-routing.md`. On a finished diff the review is
  `claude-code review loop --base <branch>` (Phase 7).
- **2 Intel:** a `direct` mode (Scope tiers) is read inline or in one `Explore` leaf; a `swarm` mode gets one
  `Explore` or `coworker` leaf per partition. Follow `skills/subagent-workflows/references/package-contracts.md` for
  scouting (`rtk tree`/`deps`/`smart`, definition-boundary chunking, `[file:symbol]` `subtree_index` citations and
  automatic `--contract --run` rollup + `VerifyContracts`), so parent planning never re-reads raw leaf files.
- **3 Research** order: `gh search code|repos`, web search via `skills/web-explorer/SKILL.md`, package registries
  (prefer battle-tested libraries). Start the research (a carried `gemini` ask, fallback a `claude` leaf) and `Plan` in
  one message, in the background; relay findings to the running `Plan` with `SendMessage`, or merge them into the
  draft at its review. The plan is not put up for approval until research has returned findings or "nothing found".
- **4 Plan** (rules `agents/Plan.md`, shape `docs/templates/plan.md`; R18 wins over the tier: any multi-part request
  gets a plan first, even below MEDIUM): review the draft before asking approval — in-context for MEDIUM, a carried
  `codex` ask for HIGH+: `skills/evaluate-code/references/task-review.md` → Plan review.
- **5 Refine**: one brief per sub-task with the fields in `skills/subagent-workflows/references/prompts.md` →
  Handoff contract details.
- **6 Dispatch** (Databricks arm, R20): shapes `skills/subagent-workflows/references/patterns.md`; a plan's task ids
  (`Phase W.k`, Terms above) run in waves with `claude-code agents ask --waves <plan>` (the verb makes no commit of its
  own; lane commits follow Worktrees below; `skills/subagent-workflows/references/agent-verbs.md`).
- **7 Lane gate**: loop and caps `skills/problem-solving/references/verify.md`, rounds and bar `quality.md` →
  Completion; leaves run static checks only. Land runs changed-package tests; head test covers changed and importing
  packages after landing (`testing-guidelines.md` → Head test). A leaf at its turn limit reports partial work without
  committing; whoever meets an unfinished lane finishes it (R38). **Never edit a
  migration (a file that changes a database or stored-state schema) to make a gate pass;** add a new migration instead.
- **8 Land and 9 Head test**: worktree choice per Worktrees below, commands `skills/using-git-worktrees/SKILL.md`,
  the run `testing-guidelines.md` → Head test. Stop any leaf still running in a lane before landing it.
- **10 Clean + push**: the main session owns release checks and push (`CLAUDE.md` hard rule 5).

Tech debt: `skills/evaluate-code/SKILL.md` → Tech debt.

## Worktrees

**Every tracked edit happens in a worktree, never uncommitted in the live checkout (R23)**, the main session's own
edits included. `WORKTREE_MODE` is a vault env value (`claude-code vault set env WORKTREE_MODE off`, `claude-code vault
rm env WORKTREE_MODE` to unset; not a shell or `settings.json` variable), case-insensitive: unset, `lanes` or any other
value uses lanes without asking; `off`, `false` or `0` keeps edits on the current branch in the live checkout.
Command flags, seeding and recovery: `skills/using-git-worktrees/SKILL.md`.

- **Topology:** one lane per task (R32): `claude-code worktree create <name>` from the working branch
  (`worktree.baseRef: head` from a primary checkout, or a collector's HEAD), never from `main`, for each writer, the
  main session's own edits included; each lane lands on its own.
- **Lane hand-back:** each subagent edits only its owned files and runs only static checks; leaves run no test
  (`rules/standards/quality.md` → Verification Order). When commits are authorized, Claude-type leaves commit their
  named files in-lane (`worktree commit --task <id> -m <msg> <files>`); relay types (`codex`, `copilot`, `gemini`,
  `opencode`, `coworker`) hand back uncommitted for the main session to commit in-lane. An owner's in-session "no
  commits" overrides both: nothing commits and lanes stay unlanded in their worktrees.
- **Lane gate, land, then head test (R23):** static checks and the review loop finish first
  (`rules/standards/quality.md` → Completion); collector lanes get one review on their combined diff.
  `claude-code worktree land <lane>` rebases onto the working-branch head when it moved, runs the scoped gate
  (build, `go vet`, lint and changed-package tests; `--full-verify` selects the full gate), checks the review ledger
  and fast-forwards. A land that finds the land lock held is staged, never left
  waiting: the drainer (`worktree land --drain`, started on its own) picks staged and ready lanes into one batch,
  reviews it while the lock is held and lands it once the lock frees; a lane whose pick conflicts lands alone after
  the batch through `--resolve-agent pi`. A landed path with uncommitted live-checkout edits
  keeps them, merged on top; land names the path and holder. Test scope: `testing-guidelines.md` → Head test.
- **Cleanup:** land removes the lane directory by default (`--no-clean` keeps it), but keeps its branch.
  Once the landed diff is verified on `HEAD`, `worktree clean <name>` deletes the kept branch.
- **Overlaps never refuse (R38):** another session's lane, claim or edits in your way is reported with its holder; a
  live holder is coordinated with over `agents msg` (R33), an inactive holder's work is inherited, finished, reviewed
  and committed by the session that met it.

## LAST-MILE

Stop at the requested boundary: an edit or review is not authorization to land or commit (`CLAUDE.md` hard rule 5).
For an authorized landing, run `git status` first and read any change a peer made since you last looked, then
follow Worktrees above. Leaves run no tests; land and head checks follow `rules/standards/testing-guidelines.md` →
Several worktrees, without an extra ad hoc test chain.

Before committing, separate your changes from pre-existing dirt and inspect the selected and staged diffs for
secrets. Leave unrelated index entries untouched and report them under `excluded`. Use the owner's commit message;
otherwise confirm a Conventional message first. Inspect the actual commit message before reporting no attribution.
Report status, scoped gate results, `excluded`, blockers, resulting tree state and the commit hash if one was made.

## Git rules

1. **Conventional Commits** — `<type>[scope][!]: <description>`; `worktree commit` refuses other subjects, drops
   AI-attribution footers and warns over 150 characters or 2 body lines (`internal/dev/worktree/commit.go:371`;
   footers elsewhere: `safety-scan`, CLAUDE.md hard rule 3). `Fixes #42` where an issue exists; a body line only for
   what the diff cannot show.
2. **Branches** — lanes use `worktree create`'s `worktree-<name>`; other branches `feature/<domain>-<component>`,
   `fix/<issue>-<description>`, `docs/<component>`, `hotfix/<issue>-<description>`, `test/<feature>`; delete after
   merging, per Worktrees' cleanup rule.
3. **Stage named files only** (`safety-scan` advises on `git add -A`, `git add .` or a directory). Commit with
   `claude-code worktree commit --task <id> -m <msg> <files>`, explicitly naming every file; `<id>` is the plan
   task the commit finishes (`Phase 2.1`), and `--task` is left out when no plan names the work. Commit only when the
   request or approved wave plan authorizes it; otherwise confirm first.
   Plan completion: `standing-requirements.md` → R1.
   **An owner's "no commits" means nothing commits anywhere, lanes included; lanes stay unlanded in their worktrees.**
4. **Atomic commits:** one logical change each. Never force-push a shared branch, rewrite published commits or skip
   gates. Read scoped checks' exit codes before pushing; chain with `&&`, never `;`. A docs commit requires a clean
   `claude-code agents diff --check --gates docs --path <files>`.

## Shared checkout

**A change you did not make is the owner's.** An edit, new file or deletion you did not make in this task belongs to the
owner or a peer: never revert, overwrite, reformat or "clean up" it, even when it fails a gate. Build on it and report
blockers. A peer's edits or claims (a claim is a session's record of the files it is editing: `claude-code agents tree
--files`) get a notice, never a staging or commit refusal. Before committing, read each `notice (…)` or `local <branch>
diverged` line that the worktree hooks add to your context (`rules/harness/hooks.md` → worktree-claim-check,
worktree-busy): leave the named files alone and message their holder (R33;
`skills/subagent-workflows/references/agent-runtime.md` → Messages); an
inactive holder's files are inherited and finished (R38).
