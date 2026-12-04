---
name: codegraph
description: >-
  Use claude-code graph (sync, check, impact, dependents, callers, split, readme, serve --mcp) to map blast radius,
  verify downward layer rules, partition scope into wave-ordered parts (intra_wave_edges: 0), and feed parallel
  worktree lanes and the speculative merge train. Use when inspecting repo structure, checking layers, splitting work
  into waves, or verifying graph-driven lane readiness.
schema: 1
inputs:
  lane:
    type: string
    required: true
    description: Worktree lane name (e.g. w1-core-graph)
  target:
    type: string
    default: main
    description: Target branch for the speculative merge train
  paths:
    type: list
    description: Repository-relative paths or packages to split and own
  clean:
    type: bool
    default: true
    description: Sweep merged dead-owner worktree after landing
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
  scope: global
  paths:
    - "internal/tools/codegraph/**"
    - "internal/core/graph/**"
    - "internal/flow/lane/**"
    - "internal/flow/coord/**"
    - "skills/codegraph/**"
  version: "1.0.0"
---

# Codegraph and Wave-Ordered Lanes

Isolate edits inside linked worktrees under `~/worktrees/<repo>/<lane>`, verify readiness with `go build` and `go vet`,
and land lock-free through `internal/flow/lane` using atomic git-ref compare-and-swap
(`refs/lanes/<lane>/{landed,ejected}`)
and the monthly receipt log (`<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`).

## When to use

- Executing a plan task or parallel wave in an isolated checkout (`~/worktrees/<repo>/<lane>`).
- Landing verified lane commits onto the target branch through the speculative ladder merge train.
- **Not for:** read-only codegraph or memory queries that modify no files.

## Workflow

Verify all builtin bindings at any time with `claude-code workflow inspect codegraph`. For multi-lane waves, pass
`split.slices` into a `kind: fan_out` stage so each disjoint part owns its own lane.

### Step split: Compute wave-ordered parts from the codegraph

Run `graph.split` over the target paths so waves correspond to import levels (`intra_wave_edges: 0`), every part has a
disjoint `owns` list, and `slices` is directly consumable by `kind: fan_out`.

```yaml
key: split
kind: builtin
use: graph.split
output:
  waves: int
  intra_wave_edges: int
  parts: "[]Part"
  slices: "[]Slice"
```

### Step create: Create worktree lane and seed caches

Create the linked worktree at `~/worktrees/<repo>/<lane>`, record any stacked parent lanes in
`refs/lanes/<lane>/parent` (`schema: 1`), and seed untracked build caches via copy-on-write reflinks
(`internal/flow/lane/seed`).

```yaml
key: create
kind: builtin
use: lane.create
needs: [split]
output:
  worktree_dir: path
  branch: string
  target: string
  parent_ref: string
```

### Step execute: Implement owned changes in the lane

Edit only the files in `owns`, verify downward layering (`claude-code graph check` / `graph.check`), and commit named
files inside the lane without AI-attribution footers.

```yaml
key: execute
kind: agent
performer: worker
context: fresh
needs: [create]
input_from:
  worktree_dir: create.worktree_dir
owns: ["**"]
output:
  commit_oid: string
  files: "[]path"
check: [schema, cites, owns, command]
```

### Step lane-gate: Run scoped build and vet readiness gate

Run `internal/flow/lane/gate` (`go build ./... && go vet ./...`) across changed packages and their direct `codegraph`
importers inside a pooled verification slot (`internal/flow/lane/pool`).

```yaml
key: lane-gate
kind: builtin
use: lane.gate
needs: [execute]
input_from:
  worktree_dir: create.worktree_dir
output:
  passed: bool
  exit_code: int
  output: string
check: [command]
```

### Step enqueue: Enqueue lane in the speculative merge train

Write `refs/land-queue/<target>/<20-digit-ns>-<lane>`, stack queued lanes in memory via `git merge-tree --write-tree`,
verify prefix rungs in parallel, fast-forward `<target>`, and write the terminal receipt to
`refs/lanes/<lane>/landed` (or `refs/lanes/<lane>/ejected`) plus `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`.

```yaml
key: enqueue
kind: builtin
use: lane.train
needs: [lane-gate]
when: lane-gate.passed == true
output:
  result: "landed | ejected"
  receipt_ref: string
  ledger_path: path
  landed: int
  ejected: int
```

### Step sweep: Clean merged dead-owner worktrees

Run `internal/flow/lane/sweep` to remove merged worktrees whose owning process (`PID` + `Start`) is no longer alive.

```yaml
key: sweep
kind: builtin
use: lane.sweep
needs: [enqueue]
when: inputs.clean == true && enqueue.result == "landed"
output:
  removed: "[]path"
  branches: "[]string"
  skipped: int
```

## Verify

- `go build ./... && go vet ./...` exits 0 in the lane worktree before enqueueing.
- `git show-ref refs/lanes/<lane>/landed` resolves to the receipt blob after landing.

## Report

- State the lane name, worktree path, commit SHA, gate status, and terminal receipt ref (`refs/lanes/<lane>/landed` or
  `refs/lanes/<lane>/ejected`) plus the monthly JSONL ledger path.

## Gotchas

- Never write per-lane Markdown receipts into `memory/` — terminal receipts live only in
  `refs/lanes/<lane>/{landed,ejected}`
  and `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` because git-ref CAS is lock-free and avoids dirtying the memory
  bank.
- `sweep` never removes a worktree with uncommitted changes or a live owner (`proc.Alive(pid, start)`), even with
  `--force`.
