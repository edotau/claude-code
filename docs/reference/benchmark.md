---
scope: global
---

# Benchmark Loop Reference (`claude-code review run|audit --benchmark`)

Language-agnostic benchmark optimization, profiling, and regression loop implemented natively in Go
(`workflow.BenchmarkProgram` in `internal/workflow/bench_flow.go` + `internal/tools/analyze`). Go is the first native
driver (`go test -bench -benchmem` + `go build/vet/test -race`), with a universal `command` adapter for TypeScript,
Python, Rust, or any language.

## Commands

```bash
claude-code agents review audit --benchmark ./internal/bank --filter BenchmarkRecall --count 4
claude-code agents review run --benchmark ./internal/bank --format tree
claude-code agents review run --benchmark ./internal/bank --mode rounds --rounds 4 --early-stop=false
claude-code agents review run --benchmark ./internal/bank --mode converge --delta-bps 100 --profile deep
claude-code agents review run --benchmark --lang command --bench-cmd "claude-code review run --format json" --track-tokens --eval-skills none
```

`claude-code review` and `claude-code agents review` are identical; `claude-code workflow run benchmark` runs the same
Go program directly.

| Command / Flag | Meaning |
| --- | --- |
| `review audit --benchmark [targets...]` | Single-pass read-only `analyze.bench` baseline printing geomean `ns/op`, `B/op`, `allocs/op`, `tokens/op`, hotspots, and `profile_cards` |
| `review run --benchmark [targets...]` | Multi-round `baseline -> optimize -> compare -> verify -> gate -> persist` loop |
| `--mode default\|rounds\|converge` | `default` (up to 2 rounds), `rounds` (`--rounds N`), `converge` (loop until within `+/- delta-bps`, capped by `--max-converge-rounds` 8) |
| `--delta-bps` / `--max-regress-bps` | Convergence band (`150` = +/-1.5%) and regression guard (`300` = +3.0%) |
| `--track-tokens` / `--max-token-regress-bps` | Collect `b.ReportMetric(..., "tokens/op")` or JSON `usage`/`total_tokens` and gate token regressions |
| `--profile off\|auto\|deep\|ai` | Distill differential `pprof` CPU/alloc lines, `-gcflags=-m=2` escape remarks, `FlightRecorder` tail snapshots (`deep`), and AI cache/reasoning/DAG diagnostics |
| `workflow run benchmark --var brief="<edits>"` | Edits the optimizer worker makes, and no others; empty (default) lets it pick one |
| `--optimize=false` | Run read-only `baseline -> compare -> verify -> gate` without spawning an optimizer worker |
| `--eval-skills touched\|all\|none\|<names>` | Scenario evaluation gate reusing Go workflow and skill `scenarios` suites |

## Round semantics

- **Interleaved ABBA sampling:** `baseline` compiles pre-edit test binaries (`--build-base`); `compare` alternates base
  and head one sample at a time in ABBA order so thermal and page-cache drift affect both sides equally.
- **Significance & touched filtering:** regressions require median delta above `max-regress-bps` and Mann-Whitney U
  `p < 0.05` (`count >= 4`); only benchmarks whose package or dependency closure holds a changed file can fail a round.
- **Contention guard:** `compare` waits up to `--quiesce-wait` (`60s`) for an idle host (no proxy leases or foreign
  running dispatches) and reports `CONTENDED` rather than a false `REGRESSED` when work overlaps.
- **Multi-axis Pareto & cherry-pick:** any edit improving **at least one** axis (`ns/op`, `B/op`, `allocs/op`, or
  `tokens/op`) by `>= delta-bps` without regressing another axis is a valid win. Isolate edits per hotspot and keep only
  winning hunks (`compare.cherry_pick`).
- **Persistence:** `persist` writes `state/benchmarks/<suite>/latest.json` only after `gate.round_ok`.

## Measuring dispatch and CLI launch

`BenchmarkDispatchScale` runs a prebuilt Go task graph with four execution slots and checks that every task completes.
A width of one means a dependency chain. Width eight means eight independent chains. Width equal to the task count
means every task starts ready. The handlers do integer arithmetic, so timings measure dispatch overhead and exclude
graph construction, model calls, process startup and filesystem work.

```bash
claude-code workflow inspect benchmark
claude-code review audit --benchmark ./internal/workflow --filter '^BenchmarkDispatchScale$' --count 10 --profile off
claude-code review run --benchmark ./internal/workflow --filter '^BenchmarkDispatchScale$' \
  --mode rounds --rounds 1 --count 10 --optimize=false --save-baseline=false --profile off --format json
claude-code review audit --benchmark --lang command --bench-cmd 'exec claude-code --help' --count 10 --profile off
```

The second benchmark command runs a control on the current source. A `CONVERGED` verdict can have
`compare.improved_any=false`. To measure an edit, compile the same benchmarks before and after the edit, alternate
the binaries on an idle host, and compare the samples with `benchstat`. Check the smaller `BenchmarkConcurrentAgent`
and `BenchmarkGoroutinesOrchestrator` cases alongside the scaling results. Time fresh CLI processes separately
using matched build flags, command arguments and checkout. The command driver includes shell startup.

`skills/systems-practices/scripts/cli-latency.py` times fresh processes of two builds in alternating order with no
shell. It pipes stdout, so `agents dashboard` renders once, and writes `base.txt` and `head.txt` in benchstat format:

```bash
git archive <base> | tar -x -C /tmp/base && (cd /tmp/base && go build -o /tmp/cc-base ./cmd/claude-code)
go build -o /tmp/cc-head ./cmd/claude-code
skills/systems-practices/scripts/cli-latency.py --base /tmp/cc-base --head /tmp/cc-head --rounds 20 \
  --out /tmp/cli --case 'graph check' --case 'graph stats' --case 'agents dashboard --tree --status running'
benchstat /tmp/cli/base.txt /tmp/cli/head.txt
```
