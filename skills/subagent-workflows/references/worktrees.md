# Worktree Lanes

A lane is a linked worktree on its own branch. All lane state lives in git refs and an untracked monthly log, never
in tracked Markdown or per-lane JSON files. Policy (when to use a lane, wave sizing) lives in `docs/reference/workflow.md`
→ Worktree Lanes. To split work into wave-ordered parts with disjoint `owns`, use `claude-code graph split` or
`claude-code agents worktree run` (`docs/reference/codegraph.md`).

## When to use

- Executing one plan task or one part of a wave in isolation, or stacking a lane on another unlanded lane.
- Landing verified lane commits onto a target branch, or inspecting or cleaning lanes left behind.
- **Not for:** read-only queries that change no files; work in the main checkout needs no lane.

## Layout and refs

| Thing | Where | Package |
| --- | --- | --- |
| Worktree | `~/worktrees/<repo>/<lane>` on branch `worktree/<lane>`; the real branch `<lane>` is in the main repository | `internal/dispatch/lane` |
| Lane record | `refs/lanes/<lane>/meta` (JSON `subagents.Lane`) | `lane` |
| Stacked parents | `refs/lanes/<lane>/parent` (JSON `{schema: 1, parents: [...]}`) | `internal/tools/gitx` |
| Land queue | `refs/land-queue/<target>/<20-digit-ns>-<lane>` → lane tip OID | `gitx` |
| Train leader | `refs/lanes-train/leader` (PID + start token lease) | `internal/dispatch/lane` |
| Verify pool | `refs/lanes-pool/state` (detached scratch slots) | `internal/dispatch/lane` |
| Preserved pool work | `refs/lanes-kept/pool-<id>` (slot name without its leading dot; commit with unapplied edits) | `internal/dispatch/lane` |
| Review receipt | `refs/lanes-review/<patch-id>` | `gitx` (`docs/reference/review.md`) |
| Terminal receipt | `refs/lanes/<lane>/landed` or `refs/lanes/<lane>/ejected` | `gitx`, `lane` |
| Receipt log | `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` (UTC month, append-only) | `gitx` |

Every transition is a compare-and-swap on a ref (`git update-ref` with the expected old value). Nothing takes a file
lock or waits on another agent. A conflict returns `ErrConflict` or `ErrPoolBusy`, and the caller decides whether to
retry.

## Workflow

### 1. Create (or reuse review-fix lane)

New work gets two branches (owner, 2026-12-15): the **real** branch `<lane>`, created in the project's repository, and
`worktree/<lane>`, which the worktree edits on and which lands on the real one.

- **Ask the user where it starts, every time:** `--from main` (fresh from main or master) or `--from current` (head of
  the checkout it runs in). Without `--from`, a terminal prompts; elsewhere the command and `worktree_lane` create
  nothing and return the question. Put it to the user; never pick for them.
- **Runs are not asked:** a worktree made under a plan, review or sweep names its branch with `--base <branch>` and
  lands on that branch.
- The main folder stays on its branch at creation.

`lane.Create` / `Ensure` adds the worktree on a new branch at `Base` (default `Target`), optionally seeds caches,
and writes parent/meta refs (rolling back on error). Passing `--role review`, `--reuse`, or any `*review-fix*` slug
reuses the single active review-fix worktree across rounds `2..3` (fast-forwarding it to `Target` when clean and
merged) instead of spawning numbered `review-fixes-2..N` lanes.

### 2. Seed caches

`internal/dispatch/lane` (`Seed` / `SeedPaths`) copies top-level `node_modules`, `.venv`, `venv`, `.cache`, `target`,
`dist`, `build`, `.next`, and `.turbo` from the source checkout using copy-on-write reflinks (`cp -c` on macOS,
`--reflink=auto` on Linux) with a `cp -R` fallback. It never replaces a tracked path, an existing path, or a symlink
root. A copy that fails leaves a normal, unseeded worktree, so seeding is an optimization and never a requirement.

### 3. Stack

A lane built on another lane's unlanded work records `Parents`. The train defers a queued lane until every parent
has `refs/lanes/<parent>/landed`, and reports it under `Waiting`. Create the child from the parent's head, and
commit the parent's fixes in the parent lane.

### 4. Edit and commit

Edit only the `owns` paths. `lane.Commit` stages everything in the lane, untracked files included. It rejects AI
co-author trailers and "generated with" footers, and returns `ErrNothingToCommit` when nothing changed.
`claude-code worktree commit` then prints the review static pre-pass (quality caps, Markdown, layers) for the files
the lane changed. It only reports; the commit is already made.

### 5. Readiness gate

`internal/dispatch/lane.RunGate` runs `go build ./... && go vet ./...`, or one trusted shell command that replaces both.
It checks no review verdict and no missing tests. Before you enqueue, run it yourself in the lane together with
`claude-code graph check`. The train runs it again on each speculative rung, in a detached slot leased from
`internal/dispatch/lane.Pool`. If the pool is busy, the train returns immediately instead of waiting.

### 6. Enqueue and land

`lane.Enqueue` CAS-creates the queue ref for the branch tip. `lane.RunTrain` then lands the queue:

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

`claude-code worktree land <lane> -m "<message>"` commits the lane's changes first, then enqueues and lands in the
same call; a lane with nothing new to commit still lands its tip.

### 7. Inspect

`lane.Inspect` computes ahead, behind, dirty, queued, `Landed` and `Ejected` per lane. None of it is stored.
To check by hand:

```sh
git for-each-ref refs/lanes/ refs/land-queue/ refs/lanes-train/
git cat-file -p refs/lanes/<lane>/landed      # or .../ejected: the LandReceipt JSON
git worktree list --porcelain -z
```

### 8. Review in the main folder

`worktree land <lane>` checks the real branch out in the project's main folder, so the changed files are there to
review and ship. It leaves the folder alone, and prints the command to switch, when the folder has uncommitted edits or
is on a branch with commits the real branch lacks (`lane.Present`). Merging the real branch to main is the user's step.

### 9. Clean

- Pass `claude-code worktree land --clean <lane>` to remove landed lanes immediately. `lane.Remove` deletes the
  worktree, its `worktree/` branch, and refs (refusing unmerged/dirty trees unless `--force`); the real branch stays.
- Fan-outs retain released leases until their report is built, then reset applied or empty leaf trees and keep at
  most `workflow.DefaultSlots+1` clean idle trees warm. Unapplied work, including collector commits, is saved under
  `refs/lanes-kept/pool-<id>` before its tree is removed; cleanup prints the ref. Cleanup failures are notices and
  never change the dispatch result. Inspect saved work with `git show <ref>` or recover it on a branch.
- `claude-code worktree sweep` applies the same pool cleanup to dead runs, including unregistered `.pool-*` trees;
  `--dry-run` names planned removals and preservation refs without changing them. Live or unverifiable pool owners
  remain protected, including owners in another run.
- Ordinary lanes with no recorded owner are removable when clean and contained in their target, the sweep target
  (default `HEAD`) or `main`, provided no live process has its working directory inside. Unmerged, dirty, occupied,
  locked and foreign-host trees name the specific reason they remain. A recorded live owner is never overridden by force.

## Verify

- In the lane: `go build ./... && go vet ./...` and `claude-code graph check`, plus a live check of the changed verb.
- After landing: `git cat-file -p refs/lanes/<lane>/landed` and the row in
  `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` match the target's new tip. `<StateDir>` is the harness config
  directory's `state/` (`internal/platform/paths.StateDir`).

## Gotchas

- Never write lane state into tracked files (`lane.json`, Markdown ledgers). Receipts live only in
  `refs/lanes/<lane>/{landed,ejected}` and the monthly JSONL log.
- A busy leader or pool is an answer, not a failure. Do not loop waiting; the live leader lands queued work.
- Filesystem age never implies ownership; sweep checks ancestry, cleanliness and process working directories.
- Use the lane name (the worktree directory name) for lane operations, not the `worktree/<lane>` branch.
