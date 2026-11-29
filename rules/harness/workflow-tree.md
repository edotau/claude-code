---
paths:
  - "**/*"
---
# Workflow and Worktrees

One process from request to commit: the pipeline says which phases a task runs, Worktrees says which tree each phase
works in and how lanes are collected and landed, LAST-MILE (the steps before a commit) and the git rules cover the
commit, and the last section protects the shared checkout.

## Workflow

The pipeline for non-trivial work; dispatch follows `CLAUDE.md` guideline 3, brief and relay rules
`skills/subagent-workflows/SKILL.md`. Skip phases outside the requested scope, including commits for an edit-only task.
Phase 0 is the classification under Scope tiers; the Phases table covers Phases 1–10.

```text
0 CLASSIFY → 1 REVIEW → 2 INTEL → (3 RESEARCH + 4 PLAN, together) → [5 REFINE: when needed] → 6 DISPATCH → 7 COLLECT → 8 VERIFY → 9 LAND → 10 COMMIT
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
- The Databricks arm (R20) is the default route of a dispatched leaf: one of the configured Databricks workspace
  profiles, a different one per dispatch in turn. It is chosen per dispatch and is not a session state; a leaf whose
  brief or overlay names a route uses that route.
- A carried ask runs another agent's CLI through `claude-code agents ask --carry` and passes its output back
  unchanged. Pi is an agent CLI the harness runs on Databricks; the pi runner is Pi running another agent's task.
  Both: `rules/harness/pi-carried.md`. The relay types are the five Agent types that
  forward a task to another CLI: `codex`, `copilot`, `gemini`, `opencode`, `coworker` (`rules/harness/agent.md`).
- A lane is the linked git worktree one parallel subagent writes in. The collector is the worktree that gathers the
  lanes and is the one landed. LAST-MILE is this file's section on the steps before a commit.

### Scope tiers (Phase 0: classify)

| Scope | Signal | Usual mode (`plan partition` computes it) and phases |
| --- | --- | --- |
| TRIVIAL | Single-line fix, typo, rename | direct (inline in the current thread); `go vet` + `claude-code agents lint <files>` only, then Phase 10 when a commit is authorized |
| LOW | Anything smaller than MEDIUM: one directory, or `<= 5` files in one package | direct (inline in the current thread); phases 2 and 8 on the working-tree diff, a targeted test in place of Phase 9, then Phase 10 when a commit is authorized |
| MEDIUM | 2+ directories that together hold `> 5` files, or that span 2–3 packages | swarm; phases 1, 2, 4 and 6–10, plus 3 and 5 when their rows apply |
| HIGH | Cross-module, `4+` packages | swarm; as MEDIUM |
| EPIC | Multi-session, architectural | swarm; HIGH's phases, one plan wave per session |

**Three choices, made differently.** The tier (the table's first column) picks which phases run. Its counts (files,
directories, packages) are the ones `plan partition` reports; the words (cross-module, architectural, multi-session) are
the session's judgment and can raise a tier, as can the session's choice to dispatch a partition on its own. The mode,
direct or swarm, is computed: `claude-code plan partition <path>...` prints it and, for a swarm, one task line per
partition with disjoint `owns:`. It is `swarm` when the paths span more than one directory and hold more than 5 files or
more than one package; otherwise `direct`. The command picks the partitions itself: 3 to 5 of them, found below the
common parent of the given paths by descending at most 3 directory levels. Above 15 packages it prints a `large` line;
`--run` dispatches at once, so ask the owner before passing `--run` on such a scope. Add `--run "<task>"` to dispatch
one leaf per partition and wait for them (`--agent` and `--overlay` work as on `agents ask`:
`skills/subagent-workflows/references/agent-verbs.md`, overlay keys `rules/harness/agent.md` → Overlay). When the
computed mode is `direct`, `--run` dispatches nothing. This is the one statement of the rule; other files point here.
Whether the leaves get git worktrees is a third, separate choice: a swarm does not by itself mean lanes. Worktrees below
decides it from `WORKTREE_MODE` and from how many subagents write in parallel.

### Phases

| Phase | Agent / command | Output | Gate |
| --- | --- | --- | --- |
| 1. Review (MEDIUM+) | `Plan`, or a carried `codex` ask | Refined Task Brief | READY / NEEDS CLARIFICATION |
| 2. Codebase intel | Scoped `Explore` leaves, or one carried `gemini` sweep | Codebase Context Brief | Structure, conventions, deps |
| 3. Research (only when the change adds a new utility, dependency or abstraction; runs beside Phase 4, and its findings join the plan before approval) | `gh search`, `skills/web-explorer/SKILL.md`, or a carried `gemini` ask | Prior art + library refs | ≥1 reference, or "nothing found" |
| 4. Plan (MEDIUM+) | `Plan` | Plan with task breakdown | User approval |
| 5. Refine (the session adds it when a brief would not stand alone) | `general-purpose` | Self-contained brief per sub-task | Cold-start test: a reader holding only the brief could do the task |
| 6. Dispatch | `skills/subagent-workflows/SKILL.md`; `claude-code worktree create` per Topology when Worktrees below allows lanes (the `WORKTREE_MODE` ask comes before the first parallel dispatch) | Completed sub-tasks | Each leaf has handed back |
| 7. Collect | `claude-code worktree collapse <collector> <lanes...>`; skipped when no worktree was used or the collector is the only one | One collector holding every lane | No leaf still running |
| 8. Verify & Review | `Skill(simplify)` + review loop (`rules/standards/quality.md` → Completion) on the collector, or on the working-tree diff when no worktree was used | Simplified, review-clean diff | Every finding fixed or contested with a cite (`quality.md` → Completion) |
| 9. Test & Land | `claude-code worktree land <collector>` (its scoped gate: changed and importing packages, in the collector); with no worktree, run that gate on the live checkout with `claude-code agents diff --check` | Tested, landed diff, uncommitted | Final test gate green |
| 10. Commit | Main session, only when authorized: LAST-MILE below; then `worktree clean` | Commit on the local branch; a push only per `CLAUDE.md` hard rule 5 | Nothing of this task left uncommitted; others' files stay, listed under `excluded` |

- **1 Review** vets the request before code: checklist and verdicts `skills/evaluate-code/references/task-review.md`,
  agent choice `skills/subagent-workflows/references/cost-routing.md`. The same pass on a finished diff is
  `claude-code codex review [--adversarial] --base <branch>`, around Phase 8.
- **2 Intel:** a `direct` mode (Scope tiers) is read inline or in one `Explore` leaf; a `swarm` mode gets one
  `Explore` leaf per partition, at most 5. Read files over ~1,500 lines in symbol-boundary chunks (`func`/`type`).
  Each leaf's bottom-up contract is the typed return's `subtree_index`
  (`skills/subagent-workflows/references/prompts.md` → Handoff contract details), so parent planning never re-reads
  raw leaf files.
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
- **7 Collect and 9 Land**: worktree choice per Worktrees below, commands `skills/using-git-worktrees/SKILL.md`.
  Stop any leaf still running on merged work; a leaf at its turn limit reports partial work without committing.
- **8 Verify & Review**: loop and caps `skills/problem-solving/references/verify.md`. Run `Skill(simplify)` and the
  other-family review loop (`rules/standards/quality.md` → Completion) on the merged collector diff **before** running
  the test suite in Phase 9, so review fixes do not re-trigger test runs. **Never edit a migration (a file that changes
  a database or stored-state schema) to make a gate pass;** add a new migration instead.
- **10 Commit** only when authorized: LAST-MILE below and `CLAUDE.md` hard rule 5; the main session owns release
  checks and push.

Tech debt: `skills/evaluate-code/SKILL.md` → Tech debt.

## Worktrees

**Default is the current branch, with no worktree.** Worktrees exist only for subagents that write while the session
keeps working; `n` counts them, and even `n = 1` counts as parallel work. `WORKTREE_MODE` is a vault env value
(`claude-code vault set env WORKTREE_MODE lanes`, `claude-code vault rm env WORKTREE_MODE` to unset; not a shell or
`settings.json` variable) case-insensitive: `lanes` uses lanes for parallel work without asking; `off`, `false` or `0`
always uses the current branch; unset, or any other value (`on`, `true`), means ask the owner once per session, before
the first dispatch that would write in parallel, whether parallel work may use lanes. With no parallel work, the live
checkout is the only tree and there is no worktree, including in `lanes` mode. Command flags, seeding and recovery:
`skills/using-git-worktrees/SKILL.md`.

- **Topology:** when lanes are in use, `n` is the number of subagents writing in parallel. `n = 1` creates one collector
  (`claude-code worktree create <name>` from the working branch), which is also the one lane, so there is nothing to
  collapse;
  `n > 1` creates one collector the same way plus one lane per parallel subagent from the collector's head. The
  collector always starts from the working branch and a lane from the collector, never from `main`.
- **Lane hand-back:** each subagent edits only its owned files and runs only static/compile checks
  (`rules/standards/testing-guidelines.md`) — no test of any shape, never repo-wide `go build ./...` or package test
  suites. When commits are authorized, Claude-type leaves commit their named files in-lane (`worktree commit --task <id>
  -m <msg> <files>`); relay types (`codex`, `copilot`, `gemini`, `opencode`, `coworker`) hand back uncommitted for the
  main session to commit in-lane. An owner's "no commits" overrides both: hand back and land uncommitted.
- **Collect, sharpen, then test once at land:** once the wave's lanes finish, the main session collapses them in one
  batch call `worktree collapse <collector> <lane1> <lane2> …` (builds and vets the batch once, per lane only after that
  fails; no per-lane review or tests). Next, run `Skill(simplify)` and the review loop (`rules/standards/quality.md` →
  Completion) on the collector. Only at the final step (`worktree land <collector>`) does the test gate run once, in the
  collector on its rebased tree, before applying the net diff uncommitted to the live checkout
  (`rules/standards/testing-guidelines.md` → Several worktrees: collapse, then test once). Once the Phase 10 commit has
  put the diff in `HEAD` (landing alone leaves it uncommitted, and the worktree stays until then; under an owner's "no
  commits" it stays until the owner commits), run `worktree clean <name>`; no finished worktree outlives its task. With
  `n = 1` there is nothing to collapse and Phase 7 does not run.

## LAST-MILE

Stop at the requested boundary: an edit or review is not authorization to land or commit (`CLAUDE.md` hard rule 5).
For an authorized landing, run `git status` first and read any change a peer made since you last looked, then
follow Worktrees above; testing belongs only at
`rules/standards/testing-guidelines.md` → Several worktrees: collapse, then test once, not in a second post-landing
gate chain.

Before committing, separate your changes from pre-existing dirt and inspect the selected and staged diffs for
secrets. Leave unrelated index entries untouched and report them under `excluded`. Use the owner's commit message;
otherwise confirm a Conventional message first. Inspect the actual commit message before reporting no attribution.
Report status, scoped gate results, `excluded`, blockers, resulting tree state and the commit hash if one was made.

## Git rules

1. **Conventional Commits** — `<type>[scope][!]: <description>`; types: `feat`, `fix`, `docs`, `style`, `refactor`,
   `perf`, `test`, `chore`, `ci`, `build`, `revert`. A subject over 150 characters warns; 2 lines max plus a
   `BREAKING CHANGE:` line. Use `Fixes #42` where an issue exists; a body line only for what the diff cannot show.
   No AI-attribution footers in commits, merges, tags or PRs (`safety-scan` blocks them).
2. **Branches** — `feature/<domain>-<component>`, `fix/<issue>-<description>`, `docs/<component>`,
   `hotfix/<issue>-<description>`, `test/<feature>`; delete after merging, subject to Worktrees' cleanup rule above.
3. **Stage named files only** — never `git add -A`, `git add .` or a directory. Commit with
   `claude-code worktree commit --task <id> -m <msg> <files>`, explicitly naming every file; `<id>` is the plan
   task the commit finishes (`Phase 2.1`), and `--task` is left out when no plan names the work. Commit only when the
   request or approved wave plan authorizes it; otherwise confirm first.
   Plan completion: `standing-requirements.md` → R1.
   **An owner's "no commits" means nothing commits anywhere, lanes included; hand back and land uncommitted.**
4. **Atomic commits:** one logical change each. Never force-push a shared branch, rewrite published commits or skip
   gates. Read scoped checks' exit codes before pushing; chain with `&&`, never `;`. A docs commit requires a clean
   `claude-code agents diff --check`. Push only as directed by `CLAUDE.md` hard rule 5.

## Shared checkout

Never `git stash` in any worktree: the stash list is shared. In `~/.claude` (the harness repository itself, one checkout
shared by every session), never stash, checkout, switch, reset, restore, `git clean`, rebase or amend a commit. Never
amend, rebase or reset commits in a shared checkout; rewrite history only in your own linked worktree, and only commits
that are not yet landed or pushed. `main` is never reset, rebased or otherwise rewritten, in any checkout. Creating a
branch with `git branch <name>` (without switching to it), unstaging a named file (`git restore --staged <file>`, which
changes only the index, never the working tree) and dry runs are fine. Coordination:
`skills/using-git-worktrees/references/shared-checkout.md`.

**A change you did not make is the owner's.** An edit, new file or deletion you did not make in this task belongs to the
owner or a peer: never revert, overwrite, reformat or "clean up" it, even when it fails a gate. Build on it and report
blockers. A peer's edits or claims (a claim is a session's record of the files it is editing: `claude-code agents tree
--files`) get a notice, never a staging or commit refusal. Before committing, read each `notice (…)` or `local <branch>
diverged` line that the worktree hooks add to your context (`rules/harness/hooks.md` → worktree-claim-check,
worktree-busy): leave the named files alone and message their holder (`rules/harness/agent.md` → Messages).
