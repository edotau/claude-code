---
when: planning, dispatching waves, managing worktrees, or landing commits
paths:
  - "internal/dev/worktree/**"
  - "internal/dev/plans/**"
  - "plans/**"
  - "skills/using-git-worktrees/**"
---
# Workflow details

Deep workflow reference for `rules/harness/workflow-tree.md`; worktree and commit policy stays in that rule.

## Workflow

The pipeline for non-trivial work; dispatch follows `CLAUDE.md` guideline 3, brief and relay rules
`skills/subagent-workflows/SKILL.md`. Skip phases outside the requested scope, including commits for an edit-only task.
Phase 0 is the classification under Scope tiers; the Phases table covers Phases 1–10.

```text
0 CLASSIFY → 1 REVIEW → 2 INTEL → (3 RESEARCH + 4 PLAN, together) → [5 REFINE: when needed]
→ 6 DISPATCH → 7 LANE GATE → 8 LAND → 9 HEAD TEST → 10 CLEAN + PUSH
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
- Databricks arm: R20. Carried asks, Pi and the pi runner:
  `rules/harness/agent.md` → Client runner (Pi and carried asks).
  The relay types are the five Agent types that
  forward a task to another CLI: `codex`, `copilot`, `gemini`, `opencode`, `coworker` (`rules/harness/agent.md`).
- A lane is the linked git worktree one writer (a subagent, or the main session for its own edits) works in. The
  head is the tip of the working branch, where lanes land as commits and the head test runs. LAST-MILE is the
  rule's section on the steps before a commit.

### Scope tiers (Phase 0: classify)

| Scope | Signal | Usual mode and phases |
| --- | --- | --- |
| TRIVIAL | Single-line fix/typo/rename | direct; `go vet` + `claude-code agents lint <files>`; 8–9 if authorized |
| LOW | One directory or `<= 5` files in one package; smaller than MEDIUM | direct; 2, 7; 8–9 if authorized |
| MEDIUM | 2+ directories with `> 5` files, or 2–3 packages | swarm; 1, 2, 4, 6–10; 3, 5 if applicable |
| HIGH | Cross-module, `4+` packages | swarm; as MEDIUM |
| EPIC | Multi-session, architectural | swarm; HIGH, one plan wave per session |

Direct means inline in the current thread, always in a lane (subject to Worktrees in the rule).

**Three choices, made differently.** The tier (the table's first column) picks which phases run. Its counts (files,
directories, packages) are the ones `plan partition` reports; the words (cross-module, architectural, multi-session) are
the session's judgment and can raise a tier, as can the session's choice to dispatch a partition on its own. The mode,
direct or swarm, is computed: `claude-code plan partition <path>...` prints it and, for a swarm, task lines
with disjoint `owns:`: swarm when the paths span more than one directory with more than 5 files or more than one
package. The first split is 3 to 5 partitions at most 3 levels below their common parent; one over 15 packages splits
again until every chunk covers at most 15; the `large: N packages; queued as C chunks in W waves` line under `mode:` is
informational, and JSON carries `chunks` and `waves`. `--run "<task>"` dispatches one leaf per chunk, a wave at a time
sized by the in-flight cap (`wave i/n: k chunks` on stderr; a failed chunk is reported and later waves still run)
and waits (`--agent`, `--overlay` as on `agents ask`: `skills/subagent-workflows/references/agent-verbs.md`,
overlay keys `rules/harness/agent.md` → Overlay). When the computed mode is `direct`, `--run` dispatches nothing.
Whether edits go in git worktrees is a third, separate choice, made the same way for both modes: the rule's Worktrees
section decides it from `WORKTREE_MODE` (lanes by default).

### Phases

1. **Review (MEDIUM+):** `Plan`, or a carried `codex` ask, produces a Refined Task Brief;
   gate: READY / NEEDS CLARIFICATION. Checklist and verdicts: `skills/evaluate-code/references/task-review.md`;
   agent choice: `skills/subagent-workflows/references/cost-routing.md`. On a finished diff the review is
   `claude-code review loop --base <branch>` (Phase 7).
2. **Codebase intel:** scoped `Explore` leaves, or one carried `gemini` sweep, produce a Codebase Context Brief
   covering structure, conventions and dependencies. A `direct` mode is read inline or in one `Explore` leaf;
   a `swarm` mode gets one `Explore` or `coworker` leaf per partition.
   Follow `skills/subagent-workflows/references/package-contracts.md` for scouting (`rtk tree`/`deps`/`smart`,
   definition-boundary chunking, `[file:symbol]` `subtree_index` citations and automatic `--contract --run` rollup
   - `VerifyContracts`), so parent planning never re-reads raw leaf files.
3. **Research:** only when adding a new utility, dependency or abstraction; beside Phase 4, findings join before
   approval. Output: prior art + library references; gate: ≥1 reference or "nothing found".
   Order: `gh search code|repos`, web search via `skills/web-explorer/SKILL.md`, package registries
   (prefer battle-tested libraries). Start research (carried `gemini` ask, fallback a `claude` leaf) and `Plan` in
   one message, in the background; relay findings to the running `Plan` with `SendMessage`, or merge them into the
   draft at its review. The plan is not put up for approval until research has returned findings or "nothing found".
4. **Plan (MEDIUM+):** `Plan` produces a task breakdown for user approval. Rules: `agents/Plan.md`;
   shape: `docs/templates/plan.md`. R18 wins over the tier: any multi-part request gets a plan first, even below
   MEDIUM. Review the draft before asking approval — in-context for MEDIUM, a carried `codex` ask for HIGH+:
   `skills/evaluate-code/references/task-review.md` → Plan review.
5. **Refine:** when a brief would not stand alone, `general-purpose` produces a self-contained brief per sub-task;
   gate: a reader holding only the brief could do the task. Fields:
   `skills/subagent-workflows/references/prompts.md` → Handoff contract details.
6. **Dispatch:** `skills/subagent-workflows/SKILL.md`; `claude-code worktree create` per Topology when Worktrees
   allows lanes. Output: completed sub-tasks; gate: each leaf has handed back. Databricks arm: R20;
   shapes: `skills/subagent-workflows/references/patterns.md`. Plan task ids (`Phase W.k`, Terms above) run in waves
   with `claude-code agents ask --waves <plan>` (the verb makes no commit of its own; lane commits follow Worktrees;
   `skills/subagent-workflows/references/agent-verbs.md`).
7. **Lane gate:** in each lane, build, vet, lint, then the review loop on the lane diff; simplify in round 1
   (`rules/standards/quality.md` → Completion). Output: review-clean lane; gate: clean ledger.
   Lanes merged into a collector get one review on the collector. Loop and caps:
   `skills/problem-solving/references/verify.md`; rounds and bar: `quality.md` → Completion.
   Leaves run static checks only. Land runs changed-package tests; head test covers changed and importing
   packages after landing (`testing-guidelines.md` → Head test). A leaf at its turn limit reports partial work
   without committing; whoever meets an unfinished lane finishes it (R38). **Never edit a migration (a file that
   changes a database or stored-state schema) to make a gate pass;** add a new migration instead.
8. **Land:** `claude-code worktree land <lane>` puts lane commits on the head after a scoped gate and clean review
   ledger. Stop any leaf still running in the lane before landing. Worktree choice: the rule's Worktrees section;
   commands: `skills/using-git-worktrees/SKILL.md`.
9. **Head test:** one queued run over everything landed (`rules/standards/testing-guidelines.md` → Head test).
   Gate: green; a failure is fixed in new commits, never reverted.
10. **Clean + push:** main session: `worktree clean`; push only per `CLAUDE.md` hard rule 5. Output: clean worktrees,
    origin updated when authorized. Gate: newest head that passed; full build + `make audit` green before push.
    The main session owns release checks and push.

Leaves run no tests. Land runs build, vet, lint and changed-package tests on the rebased tree after review is clean.
Stop any leaf still running in the lane before landing.
Tech debt: `skills/evaluate-code/SKILL.md` → Tech debt.
