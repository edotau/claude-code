---
scope: global
---

# Benchmark Loop Reference (`claude-code review run|audit --benchmark`)

Language-agnostic benchmark optimization, profiling, and regression loop implemented natively in Go
(`workflow.BenchmarkProgram` in `internal/workflow/bench_flow.go` + `internal/tools/analyze`). Go is the first native
driver (`go test -bench -benchmem` + `go build/vet/test -race`), with a universal `command` adapter for TypeScript,
Python, Rust, or any language.

## Coding accuracy (offline)

Run from the repository root with Git history, `tar`, Go and the module dependencies available:

```bash
go run ./cmd/claude-code workflow eval coding --format json
go run ./cmd/claude-code workflow eval coding --attempts attempts.json --format json
```

The first command runs only historical controls. It must reproduce each original defect and pass its fix.
`scores: []` means **no model observations**. Neither command dispatches an agent. Each grade builds and executes
the selected commit's code in a fresh temporary directory, not a sandbox. Use only reviewed, trusted local commits.
`--workdir` selects the source repository root. Redirect JSON to preserve a baseline.

Give each model/runner the same three independent tasks, starting at the indicated base, without the solution commits:

| Case | Base | Task |
| --- | --- | --- |
| `script` | `62eb52c4f` | Make repeated code-mode Python scripts honor changes to `.python-version`, explicit version selection and shim delegation for `PYENV_DIR`. |
| `cursor` | `6842fc0cc` | Preserve fresh messages before an expired 8 KiB tail, exclude stale rows, isolate sessions and deliver a new row once across concurrent readers sharing a cursor. |
| `index` | `9dc2ad614` | Bound folded indexes to 12,000 bytes and 200 lines, including many repository sections; preserve manual text and leave the file unchanged if it alone exceeds the budget. |

Capture the first submitted commit before giving feedback. On failure, allow one repair using the failing behavior.
The attempts file is a schema 1 JSON object with a nonempty `runs` array. Each run has `model`, `runner`, `script`,
`cursor` and `index`. Each task has `first` and an optional `repair`, both objects containing the full local `commit` SHA,
positive `duration_ms` and nonnegative `total_tokens` from that attempt alone. Use measured values, not estimates.
Omit `repair` if none was attempted. A repair after a pass is invalid.

Repeated runs pool by model and runner. Compare `first_pass / tasks`, `repaired / repairs` (undefined without
repairs), and `solved / tasks`. Time and tokens include failed attempts; `grade_ms` measures replay separately.
The probe calls `ExecScript`, `UnreadFor`, `RenderHostIndex` and `WriteIndex` and checks observed results, not dispatch
status or self-reported success. Compiler diagnostics, process crashes and missing completion markers count as
candidate failures. Missing history, startup errors, timeouts and control mismatches stop the run rather than
producing a score. Candidate failures alone are report-only. Grading fixtures exercise the score accounting without
being included as model observations. This is a repeatable harness regression baseline, not a general coding benchmark.

## Coding accuracy (live collection)

Build one collector binary and keep that exact binary for the whole run, including resumes:

```bash
go build -o /tmp/coding-collector ./cmd/claude-code
/tmp/coding-collector workflow eval coding collect --workdir . --out /tmp/coding-matrix \
  --models all-verified --runners pi,serve --cases script,cursor,index \
  --concurrency 2 --timeout 60s --repair=true --resume --format json
```

Every collection pins the Serving surface. `--models` also accepts comma-separated exact, plain Databricks model IDs.
`all-verified` selects the currently verified Databricks Serving inventory, excludes non-chat wires and listings,
deduplicates IDs across profiles, and sorts the result. Invocation endpoints, embedding models, and unverified rows
are excluded. Explicit selections are recorded even when routing is unavailable. `--runners` accepts `pi`, `serve`,
or both; `--cases` selects any of the three cases.
Concurrency is bounded to one or two calls. The timeout covers route preparation and inference; driver cancellation
and cleanup can add time beyond the deadline. Elapsed time is measured, not inferred from token counts.

Each cell receives the same original source files and task text for its case. The prompt contains no commit IDs,
Git history, solution patch, or probe source. The dispatch runs in an empty temporary directory with `tools=false`;
a separate temporary repository contains the historical source used to apply and grade the patch. Allowed paths
are frozen per case. Only textual modifications of those existing files are accepted: no creates, deletes, renames,
mode changes, symlinks, binary patches, or changes to the grading probe. A first-pass failure permits one corrected
complete patch against the original source after behavioral or apply feedback. Passing attempts, transport errors,
unavailable routes, and grading infrastructure failures receive no repair. `--repair=false` collects first pass only.

The collector uses `agents.NewDriverRegistry` and `agents.RunDispatch`, the same trace, roster, login-slot, proxy,
credential preparation, driver adapters, supervision, and runtime records as ordinary dispatch. It supplies one
exact route hop with fallback disabled, zero dispatch retries, no output schema, and an outer context deadline.
The existing answer-only path does not run schema/empty-answer repairs. Extra dispatch tries, a changed model/runner,
or observed tools mark a protocol error. Runner defaults and already-installed adapter state remain in effect;
this experiment measures answer-only patch generation, not tools, MCP, hooks, external-agent setup portability, or
full autonomous repository editing. Pi's canonical answer-only mode intentionally omits instruction and hook tools.
No credential or budget settings are changed by collection.

At startup, `manifest.json` freezes the selected models and runners, task text, original source/prompt SHA-256,
full historical bases, allowed files, probe SHA-256, collector binary SHA-256, Go version/platform, timeout,
concurrency, and repair policy. Six historical controls must reproduce each bug and pass its fix before inference.
The index probe also requires ordinary Global links/descriptions, UTF-8/header/retrieval content, successful feasible
manual-tail writes, and stable repeat writes. Cursor exactly-once checks run twelve concurrent-reader rounds.

`--resume` creates a new run if no manifest exists; otherwise it requires the same manifest settings and collector.
For `all-verified`, resume uses the frozen model list without rediscovery. Every expected cell has a checkpoint from
the outset. Responses are saved before grading; a crash after receiving a response resumes grading without another
model call. A call interrupted before its response checkpoint becomes `not_run` with
`interrupted_call_unknown`: it may have consumed tokens, so it is never silently repeated. Finished errors are retained;
use a new output directory for another observation. Only one collector may hold an output directory at a time.

Artifacts are `manifest.json`, `report.json`, and one `<cell-id>.json` per expected model/runner/case. Each attempt keeps
the sanitized response and partial output, complete accepted patch, full candidate SHA, behavioral grade, measured
elapsed milliseconds, nullable reported usage, and an allowlist of dispatch provenance fields. Candidate commits use
a synthetic history containing only the original source snapshot and its candidate, with fixed evaluation author and
dates; patches and frozen bases reproduce those commits after the temporary repositories are removed. Runtime dispatch
IDs link to the ordinary local records. The artifact records the resolved dispatch route and any reported model; it
does not claim to observe a different final upstream workspace behind a proxy. Endpoints, credentials, environment,
raw transport errors and workspace hostnames are excluded from artifacts. Candidate code executes locally in a
temporary repository, **not an operating-system sandbox**.

| Attempt state | Interpretation |
| --- | --- |
| `passed` | Compiled candidate passed the behavioral probe |
| `wrong_code` | Candidate failed compilation or a behavioral probe |
| `invalid_patch` | Model response failed patch syntax, scope, or apply validation |
| `transport_error` | Failed/timed-out dispatch, changed pin, unexpected tools, or extra dispatch tries |
| `not_run` | Route/driver unavailable, or interrupted call with unknown completion |
| `grade_error` | Local source preparation, compiler infrastructure, or probe timeout prevented grading |
| `running` / `received` | Checkpoint is in progress; received output can be graded without inference |

`first_pass / first_graded` counts only accepted first-pass model responses (invalid patches count as failures).
`repaired / repair_graded` excludes ungraded repairs; `repairs` also counts attempted repair dispatches.
`solved / gradable` counts cells whose final attempt was graded; a failed repair transport remains ungraded even if
the first attempt was wrong. Always show `expected`, `ungraded`, transport errors, and invalid patches beside these
denominators. Pending cells have empty attempts. Usage totals include all reported attempts, including failed ones;
`total_tokens: null` means some attempted usage is unknown, while `reported_tokens` is the known subtotal and
`unknown_usage_attempts` counts missing observations. Missing or all-zero driver usage is conservatively unknown.
This schema is separate from the trusted-commit offline `--attempts` import.

Three historical regressions are a small, selected sample. A collected matrix describes these cases under these
runner settings; it is not a population coding-accuracy estimate. Controls and fixture tests are never model scores.
The [collector validation record](coding-collection.md) lists the local evidence and live-call hold.

## Commands

```bash
claude-code agents review audit --benchmark ./internal/bank --filter BenchmarkRecall --count 4
claude-code agents review run --benchmark ./internal/bank --format tree
claude-code agents review run --benchmark ./internal/bank --mode rounds --rounds 4 --early-stop=false
claude-code agents review run --benchmark ./internal/bank --mode converge --delta-bps 100 --profile deep
claude-code review audit --benchmark --lang cli                       # time every read-only command, slowest first
claude-code review run --benchmark --lang cli --filter "^graph "      # optimize the graph commands
claude-code agents review run --benchmark --lang command --bench-cmd "claude-code review run --format json" --track-tokens --eval-skills none
```

`claude-code review` and `claude-code agents review` are identical; `claude-code workflow run benchmark` runs the same
Go program directly.

| Command / Flag | Meaning |
| --- | --- |
| `review audit --benchmark [targets...]` | Single-pass read-only `analyze.bench` baseline printing geomean `ns/op`, `B/op`, `allocs/op`, `tokens/op`, hotspots, and `profile_cards` |
| `review run --benchmark [targets...]` | Multi-round `baseline -> snapshot -> optimize -> compare -> verify -> gate -> settle -> persist` loop |
| `--mode default\|rounds\|converge` | `default` (up to 2 rounds), `rounds` (`--rounds N`), `converge` (loop until within `+/- delta-bps`, capped by `--max-converge-rounds` 8) |
| `--delta-bps` / `--max-regress-bps` | Convergence band (`150` = +/-1.5%) and regression guard (`300` = +3.0%) |
| `--track-tokens` / `--max-token-regress-bps` | Collect `b.ReportMetric(..., "tokens/op")` or JSON `usage`/`total_tokens` and gate token regressions |
| `--profile off\|auto\|deep\|ai` | Distill differential `pprof` CPU/alloc lines, `-gcflags=-m=2` escape remarks, `FlightRecorder` tail snapshots (`deep`), and AI cache/reasoning/DAG diagnostics |
| `workflow run benchmark --var brief="<edits>"` | Edits the optimizer worker makes, and no others; empty (default) lets it pick one |
| `--optimize=false` | Run read-only `baseline -> compare -> verify -> gate` without spawning an optimizer worker |
| `--eval-skills touched\|all\|none\|<names>` | Scenario evaluation gate reusing Go workflow and skill `scenarios` suites |

## Whole-command timings (`--lang cli`)

`cliBenchDriver` (`internal/tools/analyze/clibench.go`) builds `./cmd/claude-code` and times 18 read-only commands as
fresh processes. It finds slow commands that no Go benchmark covers. The audit takes about 15 s.

- **Metrics:** `ns/op` is the wall time of one process. `B/op` is its peak resident memory, so a change that buys time
  with memory fails the same `--max-regress-bps` guard.
- **Comparison:** in the loop, base and head binaries alternate in ABBA order under the rules below.
- **Significance:** many commands are compared at once, so `p` must be below `0.05 / commands`, and at least six samples
  are taken per side. Without that, some command looks faster by chance in many runs of identical code.
- **Failures:** a command that works on the base build and fails on the head build is an error. One that fails on both
  is listed under `skipped`.
- **Scope:** `--filter` is a regular expression over the names the audit prints; package targets are refused. Commands
  that use the network or can start a model are left out (`doctor`, dispatches, `agents dashboard`, which takes over
  dead dispatches). To add one, extend `cliBenchCases`.
- **State:** the commands read this machine's real state, so compare builds on one machine, not numbers between
  machines.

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
- **Settling an edit:** `snapshot` records the working tree right before the worker edits it. After the gate, `settle`
  keeps the edit only on `IMPROVED`. On any other verdict, or when `compare` or `verify` failed and gave none, it writes
  the edit to `state/benchmarks/<suite>/rejected-<time>.patch` and restores the files the worker reported. Your own
  uncommitted edits and those kept in earlier rounds stay; other files that changed meanwhile are listed under `left`.
  An interrupted run does not settle.
- **Persistence:** `persist` writes `state/benchmarks/<suite>/latest.json` only after `gate.round_ok` and a successful
  `settle` that kept the edit (or when optimization is disabled); rejected edits' metrics are not saved.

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
