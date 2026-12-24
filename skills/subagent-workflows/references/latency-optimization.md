# Latency Optimization

Distilled from Anthropic's `latency_optimization` cookbook (`desk_agent`, 154 tasks x 33 configs) and live 2026-12-11
measurements against first-party Anthropic (`anthropic·api`) and Databricks Serving (`databricks` `/serving-endpoints`).

## 1. Eval-first hillclimbing loop

1. **Lock quality bar and target percentile.** Fix an accuracy floor (e.g. `>= 95%` task correctness) and pick the
   percentile users feel before touching levers: interactive or voice flows optimize `p90 TTFT`; chat, coding, and
   background leaves optimize `p50` or `p90 TTLT`; watchdog budgets cap the `p99` tail.
2. **Decompose by the latency equation.** Every task's wall time splits into:
   `TTLT ≈ calls × TTFT + output_tokens / OTPS + external_wait`
   Inspect `claude-code agents trace <id>` (`ttft`, `otps`, `in`, `out`) and usage ledger rows (`total_ms`,
   `first_token_ms`, `calls`, `cache_read_tokens`, `reasoning_tokens`) to find the dominant term before choosing levers.
3. **Shortlist, test, and verify significance.** Screen single levers first to sort them into **clear wins** (faster at
   equal quality), **ruled out** (breaks quality floor or target endpoint), and **multivariate candidates** (model x
   effort x loop interactions). Latency is noisy (`~1.6s` p90 swing across identical rounds); require `>= 3` interleaved
   trials (or bootstrap `p < 0.05`) before keeping a change.

## 2. Decision matrix by bottleneck

| Bottleneck | Primary levers | Measured effect & empirical traps |
| --- | --- | --- |
| **TTFT** (`first_token_ms`) | Trim prompt/tool payload (`--runner pi`); cache static prefix + turn 0 + tail; `max_tokens: 0` pre-warm; `thinking: disabled` or `between_tools`. | Caching cut 146K-token turn-2 TTFT `1.7s -> 0.5s` (`-85%` cost); pre-warm cut turn-1 `1.0s -> 0.8s`. **Trap:** turn-1 prefetch can *raise* p90 TTFT when upfront facts trigger turn-1 thinking. |
| **Calls** (`usage.calls`) | Prefetch deterministic context (`AppendOwnedContext`, `graph slice`); widen page/byte caps; batch parallel read-only tools (`parallel.Map`, `fan_out`); `codemode`. | Prefetch (`-13%` p50) + bigger pages (`-10%` p50) cut `calls/task` `3.5 -> 2.0` and combined with `low` effort + fast mode cut chat p50 `6.1s -> 2.3s` (`96.9%` accuracy). |
| **Output tokens** (`output` + `reasoning`) | Constrain output shape (`output_config.format` schema or N-line contract); lower `--effort` (`medium -> low`, or mid-turn `system` drop); omit tool commentary. | Two-line decision shape on `databricks` cut `CLM-008` `42.1s (4,616 tok) -> 4.7s (402 tok)` (`9.1x` faster); concise output prompts trim thinking and visible tokens together. |
| **OTPS** (decode `tok/s`) | Right-size model (`--tier fast\|standard`); first-party `speed: "fast"` (`~2x` OTPS at `2x` list price); fan out `Haiku` scouts to one `Opus`/`Sonnet` synthesizer. | Fitted OTPS: Haiku `581`, Sonnet `236`, Opus `153` tok/s. **Trap:** Haiku wrote `3x–4x` more tokens (`2,492–3,441` vs `856`) and *lost* p90 TTLT (`15.7s` vs `11.8s`). Compare `output_tokens / OTPS`, never OTPS alone. |
| **p99 worst-case tail** | **Signal + Stop** (pace via `turn_end` notice, then enforce `--max-turns` and `--timeout`); bound `max_tokens` and check `stop_reason`; background compaction; `fail_fast` / tournament hedging. | Hard timeouts alone discard partial work (`0` answer); append-only turn/clock pacing lets the leaf synthesize a valid answer on its final turn before supervisor cutoff. |
| **Perceived UX** | Stream deltas (`--format stream --text-only`, `agents tail -f`); `thinking.display: "summarized"` or `"updates"`; tool/stage progress events. | First streamed delta on `databricks`: `"updates"` `1.04s` vs `"summarized"` `2.36s` (`0.40s` vs `0.83s` on `anthropic`); `"omitted"` lowers wire bytes when no UI renders thinking. |

## 3. Measured Anthropic vs Databricks Serving wire support (2026-12-11)

Live probes against `https://api.anthropic.com/v1/messages` (`claude-*-5-5`) and Databricks
`/serving-endpoints/anthropic/v1/messages` (`databricks-claude-*-5-5`):

| Wire feature / beta header | `anthropic` direct | `databricks` serving | Harness proxy & caller behavior |
| --- | --- | --- | --- |
| Explicit `cache_control` + `max_tokens: 0` pre-warm | `200 OK` (`0.39s`) | `200 OK` (`1.08s`) | Works end-to-end on both (`cw=14,235 -> cr=14,235`). |
| Top-level `cache_control: {"type": "ephemeral"}` | `200 OK` | `200 OK` | Automatic prefix caching works on both; `withBreakpoints` preserves it. |
| Structured output (`output_config.format` JSON schema) | `200 OK` | `200 OK` | Supported on both; Pi `handback` also validates schema locally (`terminate: true`). |
| Compaction (`compact-2026-09-04`, `compact-2026-01-12`) | `200 OK` | `200 OK` | Both on-demand `compaction` (`stop_reason=compaction`) and threshold edits work. |
| Mid-turn effort (`mid-conversation-output-config-2026-07-01`) | `200 OK` | `200 OK` | `{role:"system", content:[], output_config:{effort}}` switches effort mid-thread without breaking cache. |
| Sonnet 5.5 `thinking: {"type": "between_tools"}` | `200 OK` (`0.28s` TTFT) | `200 OK` (`0.98s` TTFT) | Skips turn-1 thinking, reasons only after tool results arrive. |
| `thinking.display: "summarized"` / `"updates"` | `200 OK` (`0.83s`/`0.40s`) | `200 OK` (`2.36s`/`1.04s`) | Supported (`thinking-display-updates-2026-08-18` for `"updates"`). |
| Opus 5.5 `speed: "fast"` (`fast-mode-2026-02-01`) | `200 OK` (`~180+` OTPS) | `400` `speed: Extra inputs` | Direct-only; `Codec.FitSurface` + `headers_drop` strip `speed` and beta on `serving`/`gateway` (`X-Harness-Losses`). |
| Message threads (`message-threads-2026-08-12`, `thread`) | `200 OK` | `400` `thread: Extra inputs` | Direct-only; `Codec.FitSurface` + `headers_drop` strip `thread` and beta on `serving`/`gateway`. |
| Server PTC (`code_execution_20260120` + `allowed_callers`) | `200 OK` | `400` unsupported tool type | Direct-only; stripped on `serving`/`gateway`. Use `--runner pi --ability code_mode` instead. |

Live 3-task `desk_agent` medians (warm cache): `anthropic` `Opus 5.5 · medium` `8.25s -> 1.97s` (`4.2x` with
`low + fast + prefetch + big_pages`); `databricks` `Opus 5.5 · medium` `9.21s -> 4.83s` (`1.9x` on
`Sonnet 5.5 · medium + prefetch`, `3/3` correct), and `3x` parallel `Haiku 5.5 · low` scouts + `1x` `Opus 5.5 · low`
decision cut `CLM-008` `10.84s -> 5.05s` (`2.15x`).

## 4. Harness mappings

- **Tier, effort & warm runner (`route.Overlay`):** pick `--tier fast` + `--effort low` for scouts/extractions,
  `standard` (`Sonnet 5.5 · medium`) for normal code/tool loops on `--pool databricks`, and `deep`/`frontier`
  (`Opus 5.5`) when capability gates accuracy. Leaves run on `--runner pi`: warm RPC workers carry a `~4.2K` system
  prompt (vs `43K–100K` full vendor CLI schemas) and avoid cold Node/CLI process startup across turns. A single task
  reaches its pi worker through the opencode middle, which watches it for a timeout or a dead worker; only `--model`
  runs one task straight on pi.
- **`codemode` over `code_execution`:** where Anthropic's `code_execution_20260120` 400s on Databricks, dispatch with
  `--runner pi --ability code_mode` or `agents codemode --mcp` (`cm.callBatch`) to run multi-step
  loops, filtering, and dependent lookups inside one local JS script turn on any provider.
- **Prefetch, page size & cache hygiene:** pass `--owns` (`AppendOwnedContext`) so owned file context lands in turn 1;
  batch multi-target lookups (`claude-code graph slice a b c`, `graph impact x y --with-notes`, and
  `memory recall <q> --max-bytes 4000`); size tool outputs so common scans need 1 page instead of 4 round trips. Keep
  system prompts static-first and transcripts append-only (`ENABLE_PROMPT_CACHING_1H=1`; proxy `withBreakpoints` marks
  `system`/`tools`, `messages[0]`, and `messages[n-1]`).
- **Signal + Stop (`--max-turns` + `--timeout`):** combine hard supervisor budgets (`--timeout`, `BudgetStall`,
  `BudgetIdle`) with `--max-turns <N>` (or `maxTurns` in `agents/<role>.md`). On `--runner pi`, `handback.js` appends a
  `turn_end` pacing message (append-only, zero cache invalidation, once per tool turn without polluting `tool_result`
  data) at the penultimate turn and `>= 50%`/`80%` of deadline, then blocks non-`handback` tools past the cap so the
  model synthesizes a clean answer before hard cutoff.

```bash
claude-code agents trace <dispatch-id>                                             # inspect TTFT, OTPS, and tokens
claude-code agents review audit --benchmark ./internal/bank --profile ai           # read-only baseline + AI profile
claude-code agents review run --benchmark --track-tokens --mode converge           # Pareto opt/regression loop
claude-code agents dispatch --pool databricks --effort low -- "<scout>"            # opencode middle, warm pi worker
claude-code agents dispatch --runner pi --ability code_mode --pool databricks \
  --max-turns 4 --timeout 90s -- "<multi-lookup task>"                             # local codemode + Signal+Stop
```
