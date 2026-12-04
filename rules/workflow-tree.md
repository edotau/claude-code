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

Classify → review → intel → research + plan → refine if needed → dispatch → lane gate → land (tests once) → clean/push.
Skip phases outside the request; edit-only authorizes no commit. Dispatch: `skills/subagent-workflows/SKILL.md`,
`CLAUDE.md` guideline 3; Databricks: R20. Leaves: static checks, no tests. Stop leaves before land.
Never change migrations to pass gates; add a migration. Fix head failures in new commits, never revert.
R18: plan multi-part work. Research new utilities/dependencies/abstractions beside planning (web:
`skills/web-explorer/SKILL.md`); await findings or "nothing found" before approval. Terms, phases and scouting:
`docs/reference/workflow-tree-details.md` → Workflow.

### Scope tiers (Phase 0: classify)

- TRIVIAL: single-line fix/typo/rename; direct; `go vet` + `claude-code agents lint <files>`, then 8–9 if authorized.
- LOW: smaller than MEDIUM (one directory or `<= 5` files in one package); direct; 2, 7, then 8–9 if authorized.
- MEDIUM: 2+ directories with `> 5` files, or 2–3 packages; swarm; 1, 2, 4, 6–10; 3 and 5 when applicable.
- HIGH: cross-module, `4+` packages; as MEDIUM. EPIC: multi-session/architectural; HIGH, one plan wave per session.

`claude-code plan partition <path>...` uses the incremental codegraph by default (`--by-dir` falls back to directory
depth) to compute direct/swarm mode, disjoint ownership, Wave-1 hub isolation, and external caller context; tier
judgment can raise scope. With `--plan <file>`, codegraph also serializes cross-lane waves on acyclic indirect
blast-radius overlaps (`--group-indirect` merges them into shared lanes). Direct is inline; both modes use Worktrees
below. Partition/chunk/wave mechanics: `docs/reference/workflow-tree-details.md` → Scope tiers (Phase 0: classify).

### Phases

Phase gates: `docs/reference/workflow-tree-details.md` → Phases. Finish static checks/review before land;
collectors get one review. Land runs one test over the rebased tree before the fast-forward. Main owns release checks/push.

## Worktrees

**Every tracked edit happens in a worktree, never uncommitted in the live checkout (R23)**, the main session's own
edits included. `WORKTREE_MODE` is a vault env value (`claude-code vault set env WORKTREE_MODE off`, `claude-code vault
rm env WORKTREE_MODE` to unset; not a shell or `settings.json` variable), case-insensitive: unset, `lanes` or any other
value uses lanes without asking; `off`, `false` or `0` keeps edits on the current branch in the live checkout.
Command flags, seeding and recovery: `skills/using-git-worktrees/SKILL.md`.

**Direct or lane (owner, 2026-12-03):** the main session's first tracked edit in the live checkout gets one note
(`internal/hooks/wthook/route.go`). It says direct when the pending files fit tier LOW, no lane shares a path or package
with them, and no lane is queued to land or was active in the last 15 min; then commit on the working branch after
build, vet and the package tests. It says lane with the reason otherwise. A lane last active 15–60 min ago, or one
reached only through importers in the code graph, makes it ask: ask the owner with AskUserQuestion. Wall times
(lane: create to land; direct: first note to commit) and the load per CPU go to
`~/.claude/memory/knowledge/direct-or-lane-times.md`; the note's lane estimate is their load-normalized median times
the heavier of the current and the rows' upper-quartile load. It runs in `lanes` and `agents` mode (main session
only in `agents`). Leaves always use lanes.

- **Topology:** one lane per task (R32): `claude-code worktree create <name>` from the working branch
  (`worktree.baseRef: head` from a primary checkout, or a collector's HEAD), never from `main`, for each writer, the
  main session's own edits included; each lane lands on its own.
- **Lane hand-back:** each subagent edits only its owned files and runs only static checks; leaves run no test
  (`rules/quality.md` → Verification Order). When commits are authorized, Claude-type leaves commit their
  named files in-lane (`worktree commit --task <id> -m <msg> <files>`); relay types (`codex`, `copilot`, `gemini`,
  `opencode`, `coworker`) hand back uncommitted for the main session to commit in-lane. An owner's in-session "no
  commits" overrides both: nothing commits and lanes stay unlanded in their worktrees.
- **Lane gate, then land with one test (R23):** static checks and the review loop finish first
  (`rules/quality.md` → Completion); collector lanes get one review on their combined diff.
  `claude-code worktree land <lane>` rebases onto the working-branch head when it moved, runs the scoped gate
  (build + `go vet`), runs one uncached `go test` over changed and directly importing packages (a failure holds the
  lane; a package over 5 s is reported as a `slow:` line and still lands; only a package with a changed file in its
  own directory counts), checks the review ledger and fast-forwards. A land that finds
  the land lock held is staged, never left waiting: the drainer (`worktree land --drain`, started on its own) picks
  staged and ready lanes into one batch, reviews it while the lock is held and lands it once the lock frees; a lane
  whose pick conflicts lands alone after the batch through `--resolve-agent pi`. A landed path with uncommitted
  live-checkout edits keeps them, merged on top; land names the path and holder. Test scope: `testing-guidelines.md` →
  Land test.
- **Your land, your conflicts (owner, 2026-12-04):** the agent whose land, rebase or collapse hits a merge conflict
  resolves every conflicted file itself, keeping both sides' intent, then rebuilds, vets, re-runs the lane's review
  loop on the new range and lands; it never leaves markers, aborts to hand the conflict on, or reports it as done.
- **Cleanup:** land removes the lane directory by default (`--no-clean` keeps it) and deletes the lane branch once its
  tip is an ancestor of `HEAD`; a branch with commits not on `HEAD` stays, and `worktree clean <name>` removes it later.
- **Overlaps never refuse (R38):** another session's lane, claim or edits in your way is reported with its holder; a
  live holder is coordinated with over `agents msg` (R33), an inactive holder's work is inherited, finished, reviewed
  and committed by the session that met it.

## LAST-MILE

Stop at the requested boundary: an edit or review is not authorization to land or commit (`CLAUDE.md` hard rule 5).
For an authorized landing, run `git status` first and read any change a peer made since you last looked, then
follow Worktrees above. Leaves run no tests; land checks follow `rules/testing-guidelines.md` →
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
diverged` line that the worktree hooks add to your context (`docs/reference/hook-details-state.md` → worktree-claim-check,
worktree-busy): leave the named files alone and message their holder (R33;
`skills/subagent-workflows/references/agent-runtime.md` → Messages); an
inactive holder's files are inherited and finished (R38).
