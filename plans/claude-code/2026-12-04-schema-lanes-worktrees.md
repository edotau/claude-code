# Plan: Worktrees, lanes, dependency seeding and speculative merge train

Suggested slug: schema-lanes-worktrees

Date: 2026-12-04. Snapshot: `/Users/edotau/.claude` codegraph audit.

Status: draft. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): empty directory, no Go code
ported, no tests until a feature is finished. Citations to `internal/...` refer to `/Users/edotau/.claude` for
behaviour reference only.

## Context

**Why this plan exists (codegraph findings).** Worktree isolation and lock-free landing account for **14 packages and
~18,000 non-test Go LOC** in the old repo, yet [2026-12-04-schema-orchestration.md](2026-12-04-schema-orchestration.md)
only specifies three data structs (`Lane`, `LandItem`, `LandOutcome`) in §1.9:

| Old package | Files | Non-test LOC | Fan-in | Role |
| --- | --- | --- | --- | --- |
| `internal/dev/worktree` | 18 | 7,963 | 14 | worktree CRUD, claims, asks, notices, failures, msgs, commits (222 side-effects!) |
| `internal/dev/worktree/auditq` | 2 | 762 | 1 | background audit queue for landed commits |
| `internal/lanes/train` | 7 | 2,036 | 5 | speculative ladder merge train, non-blocking leader, bisection, R41/R42 checks |
| `internal/lanes/gate` | 4 | 1,372 | 2 | scoped verification runner, singleflight, stamps |
| `internal/lanes/lane` | 7 | 1,293 | 11 | `lane.json` metadata, overlap detection, sessions, route timing |
| `internal/lanes/seed` | 6 | 754 | 1 | APFS/reflink clone seeding of build caches/venvs/deps + free port allocation |
| `internal/lanes/refs` | 1 | 742 | 9 | atomic git-ref CAS operations (`refs/land-queue/`, `refs/lanes/`) |
| `internal/lanes/sweep` | 5 | 662 | 4 | stale/orphan worktree detection and safe cleanup |
| `internal/lanes/gitx` | 3 | 506 | 12 | plumbing git commands (merge-tree, commit-tree, update-ref `--stdin`) |
| `internal/lanes/pool` | 2 | 393 | 2 | reusable verification worktree slot pool with weighted CPU budget |
| `internal/lanes/live` | 1 | 372 | 1 | live worktree status inspection |
| `internal/lanes/hook` | 5 | 265 | 3 | git hook installation and execution inside lanes |
| `internal/lanes/review` | 1 | 191 | 3 | `refs/lanes-review/<patch>` review verdict refs |
| `internal/lanes/adapter` | 1 | 146 | 5 | bridge between `worktree` and `lanes` (only existed because the two trees were split) |

Codegraph also shows high co-change between `cli <-> dev/worktree` (weight 11), `cli <-> lanes/adapter` (4),
`lanes/gate <-> rules` (4), and `lanes/train <-> rules` (4). Rebuilding them as one cohesive subsystem eliminates the
`worktree` vs `lanes` split and the `lanes/adapter` shim entirely.

## 1. Layering and package layout (`internal/flow/lane` — rank 9)

All lane and worktree code lives under `internal/flow/lane/` (or `internal/lanes/` if promoted to rank 8.5; see D1):

| Package | Owns | Replaces |
| --- | --- | --- |
| `flow/lane/gitx` | pure git plumbing (`merge-tree --write-tree`, `commit-tree`, `update-ref --stdin`, `patch-id`, worktree add/remove) over `platform/proc.GitNUL` | `lanes/gitx` |
| `flow/lane/refs` | typed atomic ref CAS operations: land queue, parent stacking, landed/ejected receipts, review verdicts | `lanes/refs`, `lanes/review` |
| `flow/lane/seed` | fast worktree preparation: macOS `clonefile` / Linux `FICLONE` copy-on-write for heavy untracked trees (`node_modules`, `.venv`, build caches), include globs, free port reservation | `lanes/seed` |
| `flow/lane/pool` | reusable verification worktrees bounded by `Slots` and `CPUBudget` (weighted by package cost) | `lanes/pool` |
| `flow/lane/gate` | scoped build/vet/land-test runner with singleflight deduplication and patch-id stamps | `lanes/gate` |
| `flow/lane/train` | Speculative Ladder Merge Train: lock-free enqueue, non-blocking leader election, in-memory preflight stacking (`merge-tree`), parallel rung verification, binary-search ejection, atomic target fast-forward, conflict resolver worktree | `lanes/train` |
| `flow/lane/sweep` | safe garbage collection of landed, ejected-expired and orphaned worktrees (never deletes dirty/uncommitted work) | `lanes/sweep`, `lanes/live` |
| `flow/lane` | high-level lane CRUD (`Create`, `Commit`, `Stack`, `Land`, `Clean`), `lane.json` (`schema: 1`), ownership overlap checks, collector lanes, git-hook installation | `lanes/lane`, `lanes/hook`, `lanes/adapter`, `dev/worktree` (worktree half) |
| `flow/coord` | multi-session coordination logs (`Message`, `Claim`, `Ask`, `Failure`, `AuditQueue`) | `dev/worktree` (coordination half), `dev/worktree/auditq` |

## 2. Git-ref state machine (lock-free CAS)

No filesystem lock files are introduced for queueing (R40). All queue and landing transitions use atomic `git
update-ref --stdin` compare-and-swap:

| Ref pattern | Payload | Writer | Meaning |
| --- | --- | --- | --- |
| `refs/lanes/<lane>/parent` | JSON `{schema: 1, parents: []LaneName}` | `lane.Create --from` | Stacked dependency: `<lane>` cannot land until every parent is landed |
| `refs/lanes-review/<patch-id>` | JSON `orch.ReviewVerdict` (`schema: 1`) | `flow/review` | Content-addressed review verdict; survives rebase if patch-id is unchanged |
| `refs/land-queue/<target>/<20-digit-ns>-<lane>` | commit OID = lane tip | `lane.Land` (enqueue) | FIFO land queue ordered lexicographically by nanosecond timestamp |
| `refs/lanes/<lane>/landed` | JSON `orch.LandOutcome` (`schema: 1`) | `train` leader | Terminal landed receipt (`before_oid`, `after_oid`, timing) |
| `refs/lanes/<lane>/ejected` | JSON `orch.LandOutcome` (`schema: 1`) | `train` leader | Terminal ejected receipt (`reason`, `detail`, `resolver_dir`) |
| `refs/land-leader/<target>` | JSON `{pid, start, host, at}` | `train` leader | Non-blocking leader lease verified with `platform/proc.Alive(pid, start)`; dead leader is immediately replaced via CAS |

## 3. Speculative Ladder Merge Train (`flow/lane/train`)

1. **Enqueue (non-blocking):** `worktree land <lane>` verifies the lane is clean, checks `refs/lanes-review/<patch>`,
   runs R41/R42 static checks on the diff, writes `refs/land-queue/<target>/<ns>-<lane>`, and attempts leader CAS on
   `refs/land-leader/<target>`. If another live leader exists, returns immediately with `{queued: true, leader_pid}`.
2. **Preflight stacking (in-memory, zero worktree mutations):** the leader reads queued items in timestamp order,
   resolves `parents` topological order, and computes speculative trees in memory with `git merge-tree --write-tree`:
   - Item $k$ that conflicts cleanly against rung $k-1$ is ejected immediately (`reason: conflict`) with a fresh
     `resolver_dir` worktree checked out for repair, without stalling items $1..k-1$.
3. **Parallel rung verification:** each prefix rung $R_1, R_2, \dots, R_m$ is assigned a slot from `flow/lane/pool`
   and runs `gate.Run` concurrently (bounded by `CPUBudget`).
   - **Scope:** changed packages + direct importers (from `core/graph.Querier`, never re-parsing imports by hand!).
   - **Checks:** build + vet + configured gate/land-test (note: during rebuild features where no tests exist yet, the
     land gate is `go build` + `go vet` + optional `graph check` report; once a feature adds tests, R41/R42 apply).
4. **Commit & bisection:**
   - Find the highest passing rung $R_p$; atomically fast-forward `<target>` from `base_oid` to `R_p.commit_oid` via
     CAS (`update-ref`).
   - If rung $R_{p+1}$ failed while $R_p$ passed, eject lane $p+1$ (`reason: gate_failed`), re-stack remaining lanes
     onto the new target tip, and loop until queue empty.
   - If the target branch moved externally (human commit), re-read target tip and re-stack automatically.
5. **Post-land hygiene:** record `refs/lanes/<lane>/landed`, remove queue ref, append lane ledger entry to
   `memory/worktrees/` (if enabled), and enqueue `sweep` to clean the worktree once no session holds it.

## 4. Seeding, safety checks and standing rules

- **Worktree root:** `~/worktrees/<repo>/<lane>` (outside the main checkout so nested tools never double-scan).
- **Copy-on-write seeding (`flow/lane/seed`):** copies configured untracked build directories (`node_modules`, `.venv`,
  Go/Rust caches) using OS reflink (`clonefile` on macOS, `FICLONE` on Linux) so creating a worktree takes
  milliseconds and near-zero disk space. Allocates non-colliding loopback ports per lane when needed.
- **Owner exceptions carried over (when enabled by owner):**
  - **R41 (no unapproved new tests / test slowdown):** inspects diff AST via `codegraph` for new `Test*`/`Benchmark*`/
    `Fuzz*`/`Example*` functions unless `--allow-new-tests` is passed; reports slow packages (`slow:` line, never
    blocks per 2026-12-03 ruling).
  - **R42 (writer registry):** runs schema/writer check when non-test Go files change.
  - **No tests during rebuild:** while the rebuild's "no tests until feature is finished" ruling holds, the land gate
    runs build + vet + live check only.
- **Direct-or-lane routing (`wthook`):** queries `core/graph.Querier{op: overlaps, sync: skip}` against live `Claim`s
  to advise when a task overlaps an active lane (report/advise only, R40).

## 5. Open decisions

- [ ] **D1 — Package placement for lanes.**
  (a) Under `internal/flow/lane/` (rank 9, keeps 14 layers in `layers.toml`). (b) Separate `internal/lanes/` layer at
  rank 8.5 below `flow` so `flow/order` and `flow/review` can import `lanes` cleanly without sub-package coupling.
  Recommended: (a) with `within = "free"` inside `internal/flow/**` (already the rule in `layers.toml`). Answer: —
- [x] **D2 — Worktree ledger carrier (`memory/worktrees/<date>-<lane>.md`).**
  **Approved (owner, 2026-12-04):** stop writing per-lane Markdown files into `memory/`; store atomic receipts in
  the target repo's git refs (`<common git dir>/refs/lanes/<lane>/landed` and `ejected`) plus one untracked monthly
  JSONL log per repo at `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`, queried via `claude-code worktree log`.
- [ ] **D3 — Direct-or-lane timing log (`memory/knowledge/direct-or-lane-times.md`).**
  Flagged in `schema-memory-hooks.md` §5.6 as hook-written timing rows in Markdown. Move to `state/lanes/timings.jsonl`
  (`observe/telemetry`). Recommended: move to JSONL. Answer: —
