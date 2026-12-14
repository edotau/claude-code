---
name: doc-sweep
description: >-
  Graph-scoped docstring and comment cleanup workflow across concurrent worktree lanes with stale filtering, [TAG]
  memory report indexing, and regression validation. Use when sweeping comments/docstrings across touching or
  codegraph-connected files and retaining verified gotchas/invariants in memory/.
schema: 1
inputs:
  subtree: {type: string, default: "", description: "Comma-separated subtree directories, files, or packages"}
  diff: {type: string, default: "", description: "Optional git diff range to seed subtree targets (e.g. main..HEAD)"}
  depth: {type: int, default: 1, description: "Codegraph impact traversal depth (0 = seed subtree only)"}
  max_lanes: {type: int, default: 4, description: "Max concurrent subagent worktree lanes"}
  tag: {type: string, default: "DOC_SWEEP", description: "Custom [TAG] label applied to retained memory report entries"}
  slug: {type: string, default: "", description: "Optional slug for collector lane and report filename"}
  target_branch: {type: string, default: "", description: "Target branch for collector lane and optional landing"}
  dry_run: {type: bool, default: false, description: "Scan and expand graph without creating lanes or editing files"}
  land: {type: bool, default: false, description: "Fast-forward verified collector lane onto target_branch"}
  eval_skills: {type: string, default: "codegraph,problem-solving", description: "Scenario eval suites for regression checks"}
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:workflow
  - cli:memory
metadata:
  scope: global
  paths:
    - "internal/tools/analyze/comments*.go"
    - "internal/ops/docsweep/**"
    - "internal/cli/docsweep.go"
    - "skills/doc-sweep/**"
  version: "1.0.0"
---

# Doc-Sweep Workflow

Reusable, typed DAG workflow that expands target files via `codegraph`, cleans comments and docstrings across
isolated worktree lanes, filters stale or trivial removed comments against live symbols, indexes retained `[TAG]`
entries in `memory/reports/`, and verifies zero regressions before landing.

## Cleanup conventions

- **File top:** at most 1 line (`<= 120` chars) summarizing the package or module.
- **Go / TS / JS / Rust / Shell / Make / YAML:** at most 1 line (`<= 120` chars) directly above each declaration; zero
  inline, trailing, or multi-line comments inside blocks (compiler/linter directives stay).
- **Python:** 1-line module docstring (`<= 120` chars); `def`/`class` docstrings allow a 1-line summary (`<= 120`
  chars) followed by structured `Args:` / `Returns:` / `Raises:` entries (`<= 120` chars per line); zero intermediate
  body comments.
- **Redirected context:** non-obvious gotchas, invariants, or rationale removed from code move to the worker's
  `candidates` list with `[TAG]` and live-code `evidence` for `docsweep.report` validation.

```bash
claude-code doc-sweep scan internal/platform/host --depth 1
claude-code doc-sweep --subtree internal/platform/host --depth 1 --tag HOST --dry-run
claude-code doc-sweep internal/platform/host --depth 1 --tag HOST --max-lanes 4 --land
```

### Step scope: Expand subtree via codegraph, scan comments, and provision lanes

```yaml
key: scope
kind: builtin
use: docsweep.scope
timeout: 3m
input_from:
  subtree: inputs.subtree
  diff: inputs.diff
  depth: inputs.depth
  max_lanes: inputs.max_lanes
  slug: inputs.slug
  target_branch: inputs.target_branch
  dry_run: inputs.dry_run
output:
  root: string
  slug: string
  target_branch: string
  collector_lane: string
  collector_dir: string
  collector_branch: string
  child_lanes: "[]string"
  subtree_roots: "[]string"
  touched_files: "[]string"
  dirty_files: "[]string"
  clean_skipped: int
  violation_count: int
  lane_count: int
  early_done: bool
  slices: "[]Slice"
```

### Step sweep: Clean docstrings across disjoint subtree lanes

Inspect the slice's `subtree`, `violations`, and `owns` files inside `worktree_dir`. Rewrite declaration docs to fit
the 1-line `<= 120`-char rule (or Python 1-line summary + `Args:`/`Returns:` `<= 120` chars/line), delete intermediate,
trailing, and unstructured multi-line comments, and verify removed comments against live code in `candidates` (`retain`,
`drop_stale`, `drop_trivial` with `[TAG]` and `evidence`) plus `subtree_index` (`path`, `summary`, `interface`,
`invariants`, `side_effects` citing `[file:symbol]`). Run local build/vet and commit owned files without AI attribution.

```yaml
key: sweep
kind: fan_out
performer: worker
context: fresh
needs: [scope]
when: scope.early_done != true
over: scope.slices
owns: ["**"]
output:
  edited_files: "[]path"
  commit_oid: string
  candidates: "[]DocCandidate"
  subtree_index: "[]SubtreeEntry"
check: [schema, owns]
```

### Step merge: Gate and merge child worker lanes into collector

```yaml
key: merge
kind: builtin
use: docsweep.merge_lanes
needs: [scope, sweep]
when: scope.early_done != true
timeout: 5m
input_from:
  root: scope.root
  collector_branch: scope.collector_branch
  child_lanes: scope.child_lanes
  early_done: scope.early_done
output:
  merged: int
  ejected: int
  passed: bool
  summary: string
```

### Step report: Filter stale candidates and index [TAG] memory report

```yaml
key: report
kind: builtin
use: docsweep.report
needs: [scope, sweep, merge]
when: scope.early_done != true
timeout: 3m
input_from:
  root: scope.root
  worktree_dir: scope.collector_dir
  slug: scope.slug
  tag: inputs.tag
  dry_run: inputs.dry_run
  early_done: scope.early_done
  worker_items: sweep.items
output:
  report_path: string
  subtree_entries: int
  total_candidates: int
  retained_count: int
  dropped_stale: int
  dropped_trivial: int
  deduplicated: int
  tags_used: "[]string"
  indexed: bool
```

### Step validate: Verify zero comment violations, tests, and optional landing

```yaml
key: validate
kind: builtin
use: docsweep.finish
needs: [scope, merge, report]
holds: [gate]
when: scope.early_done != true
timeout: 5m
input_from:
  root: scope.root
  collector_lane: scope.collector_lane
  collector_dir: scope.collector_dir
  target_branch: scope.target_branch
  dirty_files: scope.dirty_files
  early_done: scope.early_done
  land: inputs.land
output:
  passed: bool
  remaining_violations: int
  verify_ok: bool
  landed: bool
  receipt_ref: string
  summary: string
```

### Step gate: Run scenario evaluations to confirm zero regressions

```yaml
key: gate
kind: builtin
use: eval.run
needs: [scope]
timeout: 3m
input_from:
  skill: inputs.eval_skills
output:
  skills_run: int
  total: int
  passed: int
  failed: int
  regression_count: int
  regressions: "[]string"
  eval_ok: bool
  verify_ok: bool
  bench_regressed: bool
  bench_converged: bool
  round_ok: bool
  should_stop: bool
  verdict: string
```
