---
name: benchmark
description: >-
  Language-agnostic benchmark optimization and regression loop (Go first, plus any language via command adapter)
  reusing typed scenario evaluations. Use when measuring throughput/allocations, running bounded or convergent
  optimization rounds, or validating zero behavioral and latency regressions.
schema: 1
inputs:
  lang: {type: string, default: "auto", enum: ["auto", "go", "typescript", "python", "rust", "command"], description: "Language driver (auto detects go, typescript, python, rust, or command when bench_cmd is set)"}
  targets: {type: string, default: "", description: "Comma-separated packages, directories, or files (empty auto-discovers benchmark suites)"}
  filter: {type: string, default: "", description: "Benchmark name filter/regex (Go -bench, pytest -k, vitest -t)"}
  bench_cmd: {type: string, default: "", description: "Optional custom benchmark command for any language"}
  verify_cmd: {type: string, default: "", description: "Optional custom build+test verification command for any language"}
  benchtime: {type: string, default: "200ms", description: "Per-benchmark duration (Go -benchtime)"}
  count: {type: int, default: 1, description: "Benchmark repetitions per stage"}
  short: {type: bool, default: true, description: "Pass -short to skip multi-minute soak benchmarks"}
  mode: {type: string, default: "default", enum: ["default", "rounds", "converge"], description: "Loop policy: default (2 rounds), rounds (run inputs.rounds, e.g. 3 or 4), converge (loop until delta <= delta_bps)"}
  rounds: {type: int, default: 2, description: "Round cap for default (2) or explicit rounds mode (1, 2, 3, 4)"}
  max_converge_rounds: {type: int, default: 8, description: "Safety round cap when mode=converge"}
  delta_bps: {type: int, default: 150, description: "Convergence band in basis points (150 = +/-1.5%, 100 = +/-1.0%)"}
  max_regress_bps: {type: int, default: 300, description: "Max tolerated regression in basis points (300 = +3.0%)"}
  early_stop: {type: bool, default: true, description: "Stop early when improvement falls within +/- delta_bps"}
  baseline_reuse: {type: bool, default: true, description: "Reuse previous verified compare snapshot as next round baseline"}
  optimize: {type: bool, default: true, description: "Run worker optimization agent between baseline and compare"}
  eval_skills: {type: string, default: "all", description: "Scenario eval suite(s) for regression gating (all, none, or skill names)"}
  save_baseline: {type: bool, default: true, description: "Persist verified benchmark snapshot under state/benchmarks/"}
loop:
  max_iter: 2
  until:
    - "inputs.optimize != true"
    - "gate.should_stop == true"
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:workflow
metadata:
  scope: global
  paths:
    - "internal/tools/analyze/**"
    - "internal/dispatch/eval/**"
    - "internal/workflow/**"
    - "skills/benchmark/**"
  version: "1.0.0"
---

# Benchmark Loop

Structured multi-round benchmark, optimization, verification, and scenario-eval regression loop. Built with Go as the
first native driver (`go test -bench -benchmem` + `go build/vet/test -race`) and a pluggable `BenchDriver` + universal
`command` adapter so TypeScript, Python, Rust, or any language can run through the same loop.

## Round structure & loop modes

One round runs `baseline -> optimize -> compare -> verify -> gate` (reusing `prev.compare` as `baseline` on Round 2+):

- **Default (`2` rounds recommended):** runs on every invocation, stopping after Round 1 if delta is already within
  `+/- 1.5%` (`delta_bps: 150`).
- **Explicit 3 or 4 rounds:** `--var rounds=3` or `--var rounds=4` (or `--max-iter 4`; pass `--var mode=rounds --var early_stop=false` to force all rounds).
- **Converge until plateau:** `--var mode=converge` loops until improvement is within `+/- delta_bps` (including Round 1; `--var delta_bps=100` for `+/- 1.0%`), capped by `max_converge_rounds` (`8`).

```bash
claude-code workflow run benchmark --var targets=./internal/bank --format tree
claude-code workflow run benchmark --var targets=./internal/bank --var rounds=4 --format tree
claude-code workflow run benchmark --var targets=./internal/bank --var mode=converge --var delta_bps=100
claude-code workflow run benchmark --var lang=command --var bench_cmd="..." --var verify_cmd="..." --var eval_skills=none
```

### Step baseline: Run pre-round benchmarks

```yaml
key: baseline
kind: builtin
use: analyze.bench
timeout: 5m
input_from:
  lang: inputs.lang
  targets: inputs.targets
  filter: inputs.filter
  bench_cmd: inputs.bench_cmd
  benchtime: inputs.benchtime
  count: inputs.count
  short: inputs.short
  reuse_prev: inputs.baseline_reuse
  delta_bps: inputs.delta_bps
  max_regress_bps: inputs.max_regress_bps
output:
  lang: string
  suite: string
  targets: "[]string"
  bench_count: int
  reused_prev: bool
  geomean_ns_op: number
  total_bytes_op: int
  total_allocs_op: int
  hotspots: "[]string"
  metrics: "[]BenchMetric"
```

### Step optimize: Implement optimization inferred from benchmark hotspots

Inspect `baseline.hotspots`, `baseline.lang`, and `baseline.targets`. Apply one targeted, idiomatic optimization that
reduces `ns/op`, `B/op`, or `allocs/op` without changing observable behavior or violating repo caps. Leave unrelated
files untouched.

```yaml
key: optimize
kind: agent
performer: worker
needs: [baseline]
holds: [compare]
when: inputs.optimize == true
input_from:
  lang: baseline.lang
  targets: baseline.targets
  hotspots: baseline.hotspots
  geomean_ns_op: baseline.geomean_ns_op
  total_bytes_op: baseline.total_bytes_op
  total_allocs_op: baseline.total_allocs_op
owns: ["**"]
output:
  changed_files: "[]path"
  hypothesis: string
  summary: string
check: [schema, owns]
```

### Step compare: Re-run benchmarks and compute deltas against baseline

```yaml
key: compare
kind: builtin
use: analyze.bench
needs: [baseline]
timeout: 5m
input_from:
  lang: inputs.lang
  targets: inputs.targets
  filter: inputs.filter
  bench_cmd: inputs.bench_cmd
  benchtime: inputs.benchtime
  count: inputs.count
  short: inputs.short
  baseline_metrics: baseline.metrics
  delta_bps: inputs.delta_bps
  max_regress_bps: inputs.max_regress_bps
  save: inputs.save_baseline
output:
  lang: string
  suite: string
  targets: "[]string"
  bench_count: int
  compared: bool
  ns_delta_bps: int
  bytes_delta_bps: int
  allocs_delta_bps: int
  improved: "[]string"
  regressed_benchmarks: "[]string"
  improved_any: bool
  converged: bool
  regressed: bool
  saved_path: string
```

### Step verify: Check build, vet, test correctness, and regression guard

```yaml
key: verify
kind: builtin
use: analyze.verify
needs: [compare]
timeout: 5m
input_from:
  lang: compare.lang
  targets: compare.targets
  verify_cmd: inputs.verify_cmd
  bench_regressed: compare.regressed
output:
  lang: string
  targets: "[]string"
  passed: bool
  build_ok: bool
  vet_ok: bool
  test_ok: bool
  regressed: bool
  summary: string
```

### Step gate: Run scenario evaluations and evaluate loop convergence

```yaml
key: gate
kind: builtin
use: eval.run
needs: [compare, verify]
timeout: 3m
input_from:
  skill: inputs.eval_skills
  loop_mode: inputs.mode
  early_stop: inputs.early_stop
  verify_passed: verify.passed
  bench_converged: compare.converged
  bench_regressed: compare.regressed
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
