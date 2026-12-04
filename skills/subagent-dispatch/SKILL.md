---
name: subagent-dispatch
description: >-
  Run multi-agent work end to end: decide whether to delegate, pick a shape (single leaf, parallel fan-out over
  disjoint lanes, waves from a plan, other-family review), split ownership with the code graph, write the brief,
  read what the supervisor records, check each return yourself, and hand findings back to fixing. Use when a task
  spans several packages or directories, when sending work to another agent, or when checking a subagent's return.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/core/subagents/**"
    - "internal/dispatch/**"
    - "internal/driver/**"
    - "internal/flow/workflow/**"
    - "skills/subagent-dispatch/**"
  version: "1.0.0"
---

# Subagent Dispatch

Send scoped work to other agents, keep one writer per file, and accept nothing until you have read the diff and
re-run a claim. Vocabulary: a dispatch is one attempt by one agent on one route; a step owns its attempts; the
agent's hand-back is its own report, a check is the harness's judgment.

## When to use

- The change touches several directories or packages that do not import each other.
- A second model family should read a diff you or another agent wrote.
- **Not for:** work under about five files in one package, or a step whose next move depends on what the last one
  found. Do it in-context: every hand-off costs a brief, a cold start that re-reads the code, and your review of the
  return.

## Split ownership first

One writer per file, and disjoint ownership by directory. Compute it rather than guess:

```bash
CLAUDE_CONFIG_DIR=<config dir> claude-code graph split internal/dispatch internal/flow --by dir
echo '[{"id":"a","owns":["internal/dispatch/exec"]},{"id":"b","owns":["internal/core/subagents"]}]' \
  | CLAUDE_CONFIG_DIR=<config dir> claude-code graph overlaps --tasks -
```

- `graph split` prints waves and parts with an `owns` list each; `intra_wave_edges: 0` means parts in one wave do
  not import each other and can run together.
- `graph overlaps` prints `a -> b reason: imports` when one task's files import another's. Put such pairs in
  separate waves, or give both to one leaf.
- Each writing leaf gets its own worktree lane (`skills/worktree-lanes/SKILL.md`). A shared root file (`go.mod`,
  `Makefile`, `CLAUDE.md`, `README.md`, `internal/cli/root.go`) stays with the coordinating session.

## Pick a shape

| Shape | When |
| --- | --- |
| Single leaf | One bounded task in one lane that you can describe completely up front. |
| Parallel fan-out | Two or more parts in one `graph split` wave with no overlaps; start every leaf at once. |
| Waves from a plan | Parts depend on each other; run wave 1, check and land it, then start wave 2 from that head. |
| Other-family review | Any diff about to land; reviewers from a model family other than the author's, read-only. |

A workflow skill's `kind: fan_out` step is the harness fan-out (`internal/flow/workflow`): it runs up to
`max_parallel` workers (default 5), each with its own record; writing workers must declare `owns`, and the step
fails before starting when two workers' `owns` or workdirs overlap. A member that ends with an `on_fail`
placeholder is recorded `not_run`, never as clean.

## Write the brief

Five parts, in this order (template and a worked brief: [references/brief.md](references/brief.md)):

1. **Goal:** the change in one or two sentences, with the reason.
2. **Owned paths:** exact files or directories the leaf may edit; everything else is read-only.
3. **Already ruled out:** approaches tried or rejected, and facts you checked, so the leaf does not repeat them.
4. **Done check:** the command whose output proves the goal (`go build ./...`, `go vet ./<pkg>`, a CLI run on real
   input), and what correct output looks like.
5. **Report:** a final JSON object with the `Handback` fields (`status`, `summary`, `files`, `verify`, `unfixed`),
   then a last line `UNFIXED: none` or `UNFIXED: <item>; <item>`.

Pull prior notes into the brief with `claude-code memory recall <terms> --path <owned path>`. Check the route a
leaf would get, and its model family, with `claude-code gateway resolve <agent> --task "<one line>"`.

## Abilities

Three abilities can be asked for on a dispatch: `fan_out` (one agent runs several workers), `code_mode` (the agent
writes scripts that call its tools), `code_only` (every tool call goes through scripts). `Bind` in
`internal/driver/registry` decides each one:

- No `via`, or `via: harness`: the harness's own implementation. `fan_out` is the `kind: fan_out` step and fits any
  route; `code_mode` and `code_only` need runner `pi`.
- `via: native`: the dispatch agent's own feature, applied through that driver's switch.
- `via: <agent>`: that agent's native feature.
- A choice that does not fit the route (unverified native row, wrong runner, a direct-only feature on a gateway
  route) is recorded as `applied: false` with a `reason` naming who could provide it. The dispatch still runs,
  without that ability. Read `abilities` on the record to see what was used.

## What the supervisor does, and how to word for it

`internal/dispatch/exec` supervises each dispatch under the budgets set on it (a zero budget is off):

- **stall:** silent before any output. **idle:** silent after output or a tool call. **deadline:** wall clock.
  Every event resets the silence timer; thinking counts as progress.
- On any cutoff or cancel it keeps streamed text and thinking as `partial_output`, lists `changed` files from
  `git status`, names the budget in `limit`, and writes the record before the process ends. A dispatch that was
  never cut off and ends `ok` carries `answer` instead.
- A stall, or a retryable error (`auth`, `rate_limit`, `quota`, `transient`, `timeout`), moves to the next route
  hop; an idle or deadline cutoff after start keeps its work and stops there.
- A completion lists `children_running`: dispatches whose trace names it as parent and still run. The parent is
  not finished while that list is non-empty.
- Takeover starts a successor in the prior's workdir and lane (and session, when agent and runner match), its
  prompt prefaced with the prior's status, limit, changed files and the last 4000 bytes of partial output.

So in the brief: ask for edits on disk as they are made, not one batch at the end; ask for a short progress line
between long steps; and make the done check runnable by a successor that only sees the files.

## Check every return

Never accept a self-report. For each return:

1. Read the record: `status`, `error_kind`, `limit`, `abilities`, `changed`, `children_running`
   ([references/records.md](references/records.md)).
2. Read the diff yourself (`git -C <lane> diff`, `git -C <lane> status --short`). Every changed path must sit
   inside the brief's owned paths; anything outside is a finding.
3. Re-run one claim from `verify`, usually the done check, in the lane. Record what you ran, its exit code and
   output.
4. A `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT` or `BLOCKED` hand-back, a non-empty `unfixed`, or a `failed` dispatch
   with partial work goes back out: a takeover for a cutoff, a narrower brief for a wrong approach, or finish it
   in-context from the files.

## Hand it on

- Findings from your check or from reviewers go straight back to fixing, in the same lane, with the finding text and
  its `file:line` in the brief.
- A checked lane goes to review and landing: `skills/review-loop/SKILL.md`, then `skills/worktree-lanes/SKILL.md`.
- The next wave starts from the head that contains the landed wave.

## Verify

- `go build ./... && go vet ./...` passes in every lane you accept.
- Each accepted lane's changed paths are a subset of its brief's owned paths.

## Report

- One line per dispatch: lane, agent and model, status, the claim you re-ran with its exit code, and files changed.
- End with `UNFIXED: none` or `UNFIXED: <item>; <item>`.

## Gotchas

- `partial_output` never means success: an `ok` status with an `answer` does.
- A record with `status: running` whose process is gone becomes `lost` when the reaper in `internal/dispatch/tree`
  sweeps it; treat it as a cutoff and read the lane on disk, since its record may lack `changed`.
- A reviewer that ends `not_run` judged nothing; a round with no judged reviewer is `unjudged`, never `SHIP`.
