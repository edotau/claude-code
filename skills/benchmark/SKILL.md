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
  count: {type: int, default: 6, description: "Samples per side; 4 or more enables the significance test"}
  short: {type: bool, default: true, description: "Pass -short to skip multi-minute soak benchmarks"}
  mode: {type: string, default: "default", enum: ["default", "rounds", "converge"], description: "Loop policy: default (2 rounds), rounds (run inputs.rounds, e.g. 3 or 4), converge (loop until delta <= delta_bps)"}
  rounds: {type: int, default: 2, description: "Round cap for default (2) or explicit rounds mode (1, 2, 3, 4)"}
  max_converge_rounds: {type: int, default: 8, description: "Safety round cap when mode=converge"}
  delta_bps: {type: int, default: 150, description: "Convergence band in basis points (150 = +/-1.5%, 100 = +/-1.0%)"}
  max_regress_bps: {type: int, default: 300, description: "Max tolerated regression in basis points (300 = +3.0%)"}
  track_tokens: {type: bool, default: false, description: "Track token usage metrics (tokens/op or JSON usage) and gate token regressions"}
  max_token_regress_bps: {type: int, default: 0, description: "Max tolerated token regression in basis points (0 inherits max_regress_bps when track_tokens=true)"}
  profile: {type: string, default: "auto", enum: ["off", "auto", "deep", "ai"], description: "Distill pprof/escape/mutex/FlightRecorder and AI cache/reasoning/DAG profile cards"}
  early_stop: {type: bool, default: true, description: "Stop early when improvement falls within +/- delta_bps"}
  optimize: {type: bool, default: true, description: "Run worker optimization agent between baseline and compare"}
  eval_skills: {type: string, default: "touched", description: "Scenario eval suites: touched (skills whose metadata.paths match compare.changed_files), all, none, or skill names"}
  save_baseline: {type: bool, default: true, description: "Persist verified benchmark snapshot under state/benchmarks/"}
  timeout: {type: string, default: "", description: "Go duration per go test or test-binary call (empty = 3m bench, 8m verify)"}
  quiesce_wait: {type: string, default: "60s", description: "Bounded wait for an idle host before measuring"}
  build_base: {type: bool, default: true, description: "Compile pre-edit test binaries in baseline so compare interleaves base and head"}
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

One round runs `baseline -> optimize -> compare -> verify -> gate -> persist`:

- **Interleaved samples:** `baseline` compiles pre-edit test binaries (`build_base`); `compare` builds the edited ones
  and alternates base and head one sample at a time in ABBA order, so page cache and thermal drift hit both sides.
  Every round rebuilds its base from the current tree, so Round 2 measures against Round 1's edit.
- **Significance:** a benchmark regresses when its median `ns/op` or mean `B/op` delta is over `max_regress_bps` and
  that metric's Mann-Whitney U p-value is under `0.05`; a `B/op` gain needs the same significance. Fewer than 4 samples
  per side falls back to the delta alone. Over the threshold without significance is `inconclusive`, and one
  confirmation pass re-samples those benchmarks.
- **Touched vs untouched:** only benchmarks whose package or dependency closure holds a changed file can fail a round;
  untouched ones over the threshold are listed in `untouched_noisy`.
- **Contended:** `compare` waits at most `quiesce_wait` for an idle host (no proxy leases or other running
  dispatches; in-flight model requests are reported but do not count), reruns once when other work overlapped it, and
  otherwise reports `contended: true`; the gate then says `CONTENDED`, never `REGRESSED`, and nothing is saved.
- **Timeouts:** every `go test` and test-binary call carries its own timeout under the stage cap, so Go names a stuck
  test before the stage is killed. Pass `targets`: a full-repo compare is 37 packages and 141 benchmarks.
- **Token & AI profiling:** pass `--var track_tokens=true` (and optional `--var max_token_regress_bps=N`) to collect Go
  `b.ReportMetric(..., "tokens/op")` or JSON `usage`/`total_tokens` outputs from `bench_cmd` (including
  `review run --format json`, `workflow run --format json`, and `workflow eval --format json`) and gate token regressions.
  `--var profile=auto|deep|ai|off` (default `auto`) distills differential `pprof` CPU/alloc lines, `-gcflags=-m=2`
  escape/inliner remarks, `FlightRecorder` tail snapshots (`deep`), and AI prompt-cache bust, reasoning-bloat, and
  DAG parallelism diagnostics into `profile_cards` for `optimize`.
- **Multi-axis Pareto & cherry-pick:** `baseline.hotspots` surfaces leaders across all 4 axes (`ns/op`, `B/op`,
  `allocs/op`, and `tokens/op`). Any edit that improves **at least one** axis by `>= delta_bps` while keeping every
  other axis non-regressed (`<= max_regress_bps`) is a valid Pareto win — never require all axes to improve at once.
  Keep edits atomic per hotspot and use `compare.cherry_pick` (`pareto_wins`, `noop_or_drag`, `keep_targets`,
  `revert_targets`) to cherry-pick only the winning hunks and drop no-op or dragging edits.
- **Persist:** `latest.json` is written by `persist` only after `gate.round_ok`.

- **Default (`2` rounds recommended):** runs on every invocation, stopping after Round 1 if delta is already within
  `+/- 1.5%` (`delta_bps: 150`).
- **Explicit 3 or 4 rounds:** `--var rounds=3` or `--var rounds=4` (or `--max-iter 4`; pass
  `--var mode=rounds --var early_stop=false` to force all rounds).
- **Converge until plateau:** `--var mode=converge` loops until improvement is within `+/- delta_bps` (including
  Round 1; `--var delta_bps=100` for `+/- 1.0%`), capped by `max_converge_rounds` (`8`).

```bash
claude-code workflow run benchmark --var targets=./internal/bank --format tree
claude-code workflow run benchmark --var targets=./internal/bank --var rounds=4 --format tree
claude-code workflow run benchmark --var targets=./internal/bank --var mode=converge --var delta_bps=100
claude-code workflow run benchmark --var lang=command --var bench_cmd="..." --var verify_cmd="..." --var eval_skills=none
claude-code workflow run benchmark --var lang=command --var bench_cmd="claude-code review run --format json" --var track_tokens=true --var eval_skills=none
claude-code workflow run benchmark --var targets=./internal/bank --var quiesce_wait=5m
```

### Step baseline: Run pre-round benchmarks

```yaml
key: baseline
kind: builtin
use: analyze.bench
timeout: 10m
input_from:
  lang: inputs.lang
  targets: inputs.targets
  filter: inputs.filter
  bench_cmd: inputs.bench_cmd
  benchtime: inputs.benchtime
  count: inputs.count
  short: inputs.short
  build_base: inputs.build_base
  timeout: inputs.timeout
  delta_bps: inputs.delta_bps
  max_regress_bps: inputs.max_regress_bps
  track_tokens: inputs.track_tokens
  max_token_regress_bps: inputs.max_token_regress_bps
  profile: inputs.profile
output:
  lang: string
  suite: string
  targets: "[]string"
  bench_count: int
  geomean_ns_op: number
  total_bytes_op: int
  total_allocs_op: int
  total_tokens_op: number
  hotspots: "[]string"
  profile_cards: "[]string"
  metrics: "[]BenchMetric"
```

### Step optimize: Implement optimization inferred from benchmark hotspots

Inspect `baseline.hotspots` (multi-axis `[ns,bytes,allocs,tokens]`), `baseline.profile_cards`, `baseline.lang`, and
`baseline.targets`. Apply one atomic, isolatable optimization targeting the clearest win on *any* axis (`ns/op`,
`B/op`, `allocs/op`, or `tokens/op`) without regressing another axis — do not require all axes to improve together, and
never bundle unrelated tweaks whose individual impact cannot be cherry-picked cleanly. Leave unrelated files untouched.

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
  profile_cards: baseline.profile_cards
  geomean_ns_op: baseline.geomean_ns_op
  total_bytes_op: baseline.total_bytes_op
  total_allocs_op: baseline.total_allocs_op
  total_tokens_op: baseline.total_tokens_op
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
timeout: 25m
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
  track_tokens: inputs.track_tokens
  max_token_regress_bps: inputs.max_token_regress_bps
  profile: inputs.profile
  timeout: inputs.timeout
  quiesce_wait: inputs.quiesce_wait
output:
  lang: string
  suite: string
  targets: "[]string"
  bench_count: int
  compared: bool
  ns_delta_bps: int
  bytes_delta_bps: int
  allocs_delta_bps: int
  total_tokens_op: number
  tokens_delta_bps: int
  improved: "[]string"
  regressed_benchmarks: "[]string"
  improved_any: bool
  converged: bool
  regressed: bool
  interleaved: bool
  changed_files: "[]path"
  comparisons: "[]BenchComparison"
  untouched_noisy: "[]string"
  inconclusive: "[]string"
  confirmed: bool
  contended: bool
  contended_reason: string
  profile_cards: "[]string"
  metrics: "[]BenchMetric"
```

### Step verify: Check build, vet, test correctness, and regression guard

```yaml
key: verify
kind: builtin
use: analyze.verify
needs: [compare]
timeout: 10m
input_from:
  lang: compare.lang
  targets: compare.targets
  verify_cmd: inputs.verify_cmd
  bench_regressed: compare.regressed
  timeout: inputs.timeout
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
timeout: 5m
input_from:
  skill: inputs.eval_skills
  loop_mode: inputs.mode
  early_stop: inputs.early_stop
  verify_passed: verify.passed
  bench_converged: compare.converged
  bench_regressed: compare.regressed
  bench_contended: compare.contended
  changed_files: compare.changed_files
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
  bench_contended: bool
  round_ok: bool
  should_stop: bool
  verdict: string
```

### Step persist: Save the verified snapshot after the gate passes

```yaml
key: persist
kind: builtin
use: analyze.bench
needs: [compare, gate]
timeout: 1m
when: inputs.save_baseline == true && gate.round_ok == true
input_from:
  lang: compare.lang
  suite: compare.suite
  targets: compare.targets
  persist_metrics: compare.metrics
  save: inputs.save_baseline
output:
  saved_path: string
```
