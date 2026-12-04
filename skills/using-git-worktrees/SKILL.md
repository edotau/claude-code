---
name: using-git-worktrees
description: >-
  Run isolated worktree lanes in the rebuilt harness: linked worktrees under ~/worktrees/<repo>/<lane>, reflink cache
  seeding, stacked parent refs, the build-and-vet readiness gate in pooled slots, the lock-free speculative ladder
  merge train, terminal receipts in git refs plus the monthly JSONL log, and safe sweep. Use when creating, stacking,
  gating, landing, inspecting or cleaning a git worktree lane, or working on parallel branches.
schema: 1
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:rg
metadata:
  scope: harness
  paths:
    - "internal/flow/lane/**"
    - "skills/using-git-worktrees/**"
  version: "2.0.0"
---

# Using Git Worktrees

A lane is a linked worktree on its own branch. All lane state lives in git refs and an untracked monthly log, never
in tracked Markdown or per-lane JSON files. Policy (when to use a lane, wave sizing) lives in `rules/workflow-tree.md`
→ Worktree Lanes. To split work into wave-ordered parts with disjoint `owns`, use `claude-code graph split`
(`skills/codegraph/SKILL.md`).

## When to use

- Executing one plan task or one part of a wave in isolation, or stacking a lane on another unlanded lane.
- Landing verified lane commits onto a target branch, or inspecting or cleaning lanes left behind.
- **Not for:** read-only queries that change no files; work in the main checkout needs no lane.

## Layout and refs

| Thing | Where | Package |
| --- | --- | --- |
| Worktree | `~/worktrees/<repo>/<lane>` (branch defaults to `<lane>`) | `internal/flow/lane/manager` |
| Lane record | `refs/lanes/<lane>/meta` (JSON `subagents.Lane`) | `manager` |
| Stacked parents | `refs/lanes/<lane>/parent` (JSON `{schema: 1, parents: [...]}`) | `internal/flow/lane/refs` |
| Land queue | `refs/land-queue/<target>/<20-digit-ns>-<lane>` → lane tip OID | `refs` |
| Train leader | `refs/lanes-train/leader` (PID + start token lease) | `internal/flow/lane/train` |
| Verify pool | `refs/lanes-pool/state` (detached scratch slots) | `internal/flow/lane/pool` |
| Review receipt | `refs/lanes-review/<patch-id>` | `refs` (`skills/evaluate-code/SKILL.md`) |
| Terminal receipt | `refs/lanes/<lane>/landed` or `refs/lanes/<lane>/ejected` | `refs`, `train` |
| Receipt log | `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` (UTC month, append-only) | `refs` |

Every transition is a compare-and-swap on a ref (`git update-ref` with the expected old value). Nothing takes a file
lock or waits on another agent. A conflict returns `ErrConflict` or `ErrBusy`, and the caller decides whether to
retry.

## Workflow

### 1. Create

`manager.Create` does four things:

- Adds the worktree on a new branch at `Base`. `Base` defaults to the tip of `Target`, which defaults to the current
  branch.
- Refuses if the path already exists.
- With `Seed` set, copies untracked caches into the new tree.
- Writes the parent ref (when `Parents` is set) and the meta ref.

If any step fails, Create removes the worktree and branch again. To create a lane by hand, run
`git worktree add -b <lane> ~/worktrees/<repo>/<lane> <base>`.

### 2. Seed caches

`internal/flow/lane/seed` copies the top-level directories `node_modules`, `.venv`, `venv`, `.cache`, `target`,
`dist`, `build`, `.next` and `.turbo` from the source checkout. It uses a copy-on-write reflink (`cp -c` on macOS,
`--reflink=auto` on Linux) and falls back to `cp -R`. It never replaces a tracked path, an existing path or a symlink
root. A copy that fails leaves a normal, unseeded worktree, so seeding is an optimization and never a requirement.

### 3. Stack

A lane built on another lane's unlanded work records `Parents`. The train defers a queued lane until every parent
has `refs/lanes/<parent>/landed`, and reports it under `Waiting`. Create the child from the parent's head, and
commit the parent's fixes in the parent lane.

### 4. Edit and commit

Edit only the `owns` paths. `manager.Commit` stages everything in the lane, untracked files included. It rejects AI
co-author trailers and "generated with" footers, and returns `ErrNothingToCommit` when nothing changed.

### 5. Readiness gate

`internal/flow/lane/gate.Run` runs `go build ./... && go vet ./...`, or one trusted shell command that replaces both.
It checks no review verdict and no missing tests. Before you enqueue, run it yourself in the lane together with
`claude-code graph check`. The train runs it again on each speculative rung, in a detached slot leased from
`internal/flow/lane/pool`. If the pool is busy, the train returns immediately instead of waiting.

### 6. Enqueue and land

`manager.Enqueue` CAS-creates the queue ref for the branch tip. `train.Run` then lands the queue:

1. Take the leader lease once. If a live leader holds it, return at once; that leader lands your item.
2. Pick up to 8 queued items, oldest first. Skip duplicates of a lane and lanes whose parents have not landed.
3. Stack them in memory with `git merge-tree --write-tree`, one rung per lane. A lane that conflicts is ejected at
   once, with no checkout touched.
4. Gate the top rung. If it fails, bisect. Verdicts are memoized by tree, so identical content is gated only once. A
   single failing lane is ejected only after the round's starting tip passes the same gate. If the target itself
   fails the gate (`ErrTargetBroken`), no lane is blamed.
5. Fast-forward the target by CAS. If a human commit moved the target in the meantime, restack and try again.
6. For each item, write the receipt ref and append a row to the JSONL log, then dequeue. A crash leaves the item
   queued, never lost.

### 7. Inspect

`manager.Inspect` computes ahead, behind, dirty, queued, `Landed` and `Ejected` per lane. None of it is stored.
To check by hand:

```sh
git for-each-ref refs/lanes/ refs/land-queue/ refs/lanes-train/
git cat-file -p refs/lanes/<lane>/landed      # or .../ejected: the LandReceipt JSON
git worktree list --porcelain -z
```

### 8. Clean

- `manager.Remove` deletes the lane's worktree, branch, parent ref and meta ref. Without `force`, it refuses an
  unmerged branch before deleting anything, and git keeps a dirty tree.
- `sweep.Sweep` removes only worktrees whose owner is explicitly recorded (PID plus start token) and dead, and that
  are merged into the target or explicitly abandoned.
- Sweep never removes the primary, bare, locked, unknown-owner, foreign-host or live-owner worktrees. It skips dirty
  trees too, unless `Force` is set.
- `Force` never overrides a live owner. Discarding dirty work needs the owner's authorization
  (`rules/principles.md`).
- Run `DryRun` first and read each `Skipped` reason.

## Verify

- In the lane: `go build ./... && go vet ./...` and `claude-code graph check`, plus a live check of the changed verb.
- After landing: `git cat-file -p refs/lanes/<lane>/landed` and the row in
  `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` match the target's new tip. `<StateDir>` is the harness config
  directory's `state/` (`internal/platform/paths.StateDir`).

## Gotchas

- Never write lane state into tracked files (`lane.json`, Markdown ledgers). Receipts live only in
  `refs/lanes/<lane>/{landed,ejected}` and the monthly JSONL log.
- A busy leader or pool is an answer, not a failure. Do not loop waiting; the live leader lands queued work.
- Filesystem age never implies ownership. With no recorded owner, sweep keeps the tree.
- Use the lane name (the worktree directory name) for lane operations. The branch name can differ when `Branch` was
  set.
