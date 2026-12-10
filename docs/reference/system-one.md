---
scope: harness
paths:
  - "internal/provider/routing/classify/**"
  - "docs/reference/system-one.md"
---

# System One and Jev Architecture

Design guide for embedding Open-Jev (`127.0.0.1:11401`) as a typed decision primitive in `claude-code`. All usage in
this repository stays advisory, routing, or ranking only and fails open (R40). The enforceable Go rules are in
[Enforceable Go Rules](#enforceable-go-rules) below, with the short form in [rules/tools.md](../../rules/tools.md);
centralized contracts live in `internal/assets/decisions/defaults.json`.

## Role and Boundary

Open-Jev is a non-generative decision model exposing `/v1/systemone` (loopback HTTP, prefix-cached batching). It takes
a structured JSON `state` plus a map of independent typed `questions` and returns calibrated probabilities:

| Primitive | Output | Use when |
| --- | --- | --- |
| `choice` | Selected key, per-option `probabilities`, `confidence` | Pick one item from a closed set (`1..255` options) |
| `score` | Expected `score`, per-level `probabilities`, `confidence` | Place input on an ordered rubric (`2..10` levels) |
| `noul` | Scalar `p` in `[0, 1]` | Evaluate a yes/no predicate |

Keep control flow, arithmetic, counting, date and line-number comparisons, regex extraction, schema validation, and
side effects in Go. Call Jev only at the seam where unstructured text requires judgment.

## Authoring Rules

- **Structured JSON over string templates:** pass nested JSON objects for `state`, `instructions`, and `criteria`. Point
  questions at exact fields with backticked paths (for example, `` `brief.scope` `` or `` `diff.files` ``) rather than
  interpolating values into prose.
- **Contrastive criteria:** give every `choice` option and `noul` `true`/`false` branch structured objects with shared
  keys (`what`, `not_for`, `examples`). Sharp `not_for` boundaries fix most borderline errors without retraining.
- **Atomic decomposition and parallel fan-out:** split broad judgments into narrow, independent predicates and send them
  together in one request. With `--prefix-cache` enabled, all questions in one call share the `state` prefill and cannot
  bias one another. Compose their probabilities in Go with explicit rules, weighted sums, or a lightweight local model.
- **Centralized contracts:** keep question definitions and threshold tables in versioned JSON under
  `internal/assets/` rather than burying strings and magic numbers at call sites.
- **Lean state and untrusted input:** pre-filter with SQLite FTS, AST/codegraph slices, or diff hunks in Go before
  calling Jev; unrelated context lowers accuracy. Treat external web pages and third-party repo text in `state` as
  potentially adversarial and screen them with an explicit instruction-injection `noul`.

## Thresholds and Uncertainty

Threshold the statistic that matches the question type instead of gating every call on `confidence`:

- **`noul`:** branch on `p` in three bands — act yes at `>= 0.7`, act no at `<= 0.3`, and treat `0.3..0.7` as
  uncertain (fall back, default safely, or defer to a stronger stage).
- **`choice`:** gate on `probabilities[choice]` scaled to action risk (higher bar for costlier or harder-to-reverse
  paths) and check `p_max / p_second` to spot close runners-up. For a fixed option count, `confidence` is a linear
  rescaling of `p_max` and adds no second signal. Pair open-ended choices with a **companion `noul`** asking whether any
  option applies so the model is not forced to pick a poor fit.
- **`score`:** check `confidence` first to catch bimodal splits across distant levels that the expected `score` hides,
  then branch on `score` or a target level's probability.

## Go Usage (`internal/platform/jev`)

Load centralized contracts from `internal/assets/decisions/defaults.json` once, wire `jev.NewClient` explicitly (loopback
HTTP only), batch atomic questions in one `client.Ask(...)` call, and fall back to deterministic Go logic on any error
or `nil` client:

```go
reg, err := jev.LoadRegistry(assets.DecisionDefaults())
if err != nil {
	return fallbackVerdict()
}
contract := reg.Contracts["routing"]

// Empty endpoint and zero timeout use DefaultEndpoint (loopback /v1/systemone) and DefaultTimeout (1500ms).
client, err := jev.NewClient("", 0)
if err != nil {
	return fallbackVerdict()
}

state := map[string]any{
	"prompt": prompt,
	"files":  files,
	"brief":  map[string]any{"scope": scope},
}
resp, err := client.Ask(ctx, jev.Request{
	State:     state,
	Questions: contract.Questions,
})
if err != nil {
	return fallbackVerdict() // R40 fail-open
}

tier := resp.Answers["tier"]
if tier.TopProb() >= contract.Threshold("choice_min_prob", 0.8) &&
	tier.Margin() >= contract.Threshold("margin_min", 1.5) {
	return routeVerdict(tier.Choice)
}

band := resp.Answers["mechanical_edit"].NoulBand(
	contract.Threshold("noul_no", 0.3),
	contract.Threshold("noul_yes", 0.7),
)
if band == jev.BandYes {
	return routeVerdict("fast")
}
return fallbackVerdict()
```

Use `PermuteChoice` (which preserves reversed option key order via `OrderedMap`) before labeling or training to verify
that option-order permutations do not flip `tier.Choice`:

```go
permuted := jev.PermuteChoice(contract.Questions["tier"])
checkResp, err := client.Ask(ctx, jev.Request{
	State:     state,
	Questions: map[string]jev.Question{"tier": permuted},
})
```

## Scoring and Risk Formulas

| Helper | Formula | Edge cases and notes |
| --- | --- | --- |
| `Answer.TopProb()` | `Probabilities[Choice]`, else `max_k P(k)` | Returns `0` when `Probabilities` is empty. |
| `Answer.Margin()` | `p_max / p_second` | Ratio of highest to second-highest probability; `+Inf` for a single option or when `p_second <= 0 && p_max > 0`, `0` when empty or all probabilities `<= 0`. |
| `BeamScore(probs)` | `exp((1 / n) * sum_{i=1..n} ln(p_i))` | Geometric mean across `n` beam steps; returns `0` when `probs` is empty or any `p_i <= 0` or non-finite. |
| `VerifyRisk(answerable, declines, supported)` | `answerable` if `declines >= 0.5`, else `1 - supported` | Clamped to `[0, 1]`; returns `0` on `NaN`. Compare against contract `risk_flag_min` or `risk_warn_min`. |

## Harness Patterns

| Pattern | Target packages | Mechanism |
| --- | --- | --- |
| **Batched Turn Signal Bus** | `internal/hooks/*`, `internal/provider/routing/classify` | Assemble one compact `TurnState` per event and collect subscribed hook questions into one prefix-cached `/v1/systemone` fan-out. |
| **Progressive Disclosure** | `internal/hooks/guide`, `internal/tools/instruction` | Two-stage skill/rule suggestion: skim one-line summaries (`choice` + companion `noul`), then re-check only the top 3 full headers before emitting one advisory hint. |
| **Passage Filtering and Reranking** | `internal/hooks/remember`, `internal/tools/web` | Score top-K retrieved memories or web snippets with batched `noul`s (`relevant`, `actionable`, `contradicts_premise`, `prompt_injection`); drop noise and elevate premise contradictions. |
| **Capture and Deduplication** | `internal/hooks/remember` (`Stop`, `PreCompact`, `meditate`) | Detect lasting preferences or gotchas without explicit `DECISION:`/`NOTE:` tags via `noul` + `choice`; align candidate notes against top-3 existing notes with `score` + `supersedes` `noul`. |
| **Closed-Loop Cascade** | `internal/dispatch/*`, `internal/hooks/spawn`, `internal/flow/review` | Gate upfront routing by probability; run fast/standard leaves on uncertain work and verify handbacks, citations, or diffs with Jev (`answerable`, `evidence_supports_claim`, `code_matches_claim`) to escalate only when risk fires. |
| **Hierarchical Beam Search** | `internal/tools/codegraph`, `internal/bank`, `internal/tools/instruction` | Walk package (`layers.toml`), memory, or skill trees with parallel `choice` questions whose options carry child-subtree summaries, ranking beams by `exp(mean(log(p)))`. |
| **Closed-Set Extraction** | `internal/flow/workflow`, `internal/provider/routing` | Extract candidate spans deterministically in Go, then let `choice` (or a shrinking-options loop ending on `none`) bind freeform input to valid inventory IDs, routes, or enum values. |

## Verification, Sizing, and Training

- **Label-free checks before training:** run option-order permutation (shuffle `choice` keys; inspect flips) and
  repeated self-consistency checks on unlabeled logs. Rewrite ambiguous instructions or criteria before collecting
  labels.
- **Perception vs. policy split:** treat frozen general System One Jev as the perception layer producing atomic
  probabilities, and fit a small Go weight table, logistic model, or gradient-boosted tree as the policy layer on owner
  labels and live outcomes. Iterate on candidate atomic questions against held-out owner misses before running a LoRA
  fine-tune.
- **Multi-task LoRA hygiene (when fine-tuning is warranted):** mix all active harness tasks with `>= 20%` general
  System One replay so calibration holds outside one head, fit per-task `task_temperatures` in `temperature.json`, and
  prefer organic harness labels (settled review ledgers, actual skill reads, dispatch outcomes) over subjective jury
  splits.
- **Model sizing by latency budget:** serve 2B (~170–370 ms on MPS) on interactive hot paths (`UserPromptSubmit`,
  upfront dispatch) and 9B (~360–780 ms on MPS) on asynchronous or post-hoc paths (`Stop`, `PreCompact`, `SubagentStop`,
  `review loop`).

## Enforceable Go Rules

Rules for calling Open-Jev (`/v1/systemone`) through `internal/platform/jev`.

### 1. Go Owns Deterministic Work

- Keep control flow, arithmetic, counting, date and line-number math, regex extraction, schema validation, and side
  effects in Go.
- Call Jev only when unstructured text requires classification, ranking, or predicate judgment.

### 2. Structured Contracts (`EntryType`)

- Pass structured JSON objects for `state`, `instructions`, and `criteria` (`EntryType`), never interpolated prose
  templates.
- Write `instructions` with `question`, `inspect` or `compare`, and `focus`, pointing at exact state fields using
  backticked paths (for example, `` `brief.scope` `` or `` `diff.hunk` ``).
- Give every `Choice` option and every `Noul` `true`/`false` branch contrastive `criteria` with shared `what`,
  `not_for`, and `examples` keys.

### 3. Atomic Fan-Out and Go Composition

- Split broad judgments into independent atomic questions and send them in one batched `client.Ask(...)` call so all
  questions share one prefix-cached `state`.
- Never let one model output feed another in the same request; compose returned probabilities in Go using explicit rules,
  weighted sums, or small classical models.

### 4. Centralized Contracts and Thresholds

- Define every question contract and threshold in `internal/assets/decisions/defaults.json` and load it through
  `jev.LoadRegistry(assets.DecisionDefaults())`.
- Never embed raw question strings, criteria maps, or threshold magic numbers at call sites.

### 5. Type-Specific Thresholding

- **`Noul`:** branch with `NoulBand` across three bands — yes (`>= yesMin`, default `0.7`), no (`<= noMax`, default
  `0.3`), and uncertain (`noMax..yesMin`, default to a safe fallback or escalate).
- **`Choice`:** gate on `TopProb()` scaled to action risk and check `Margin()` (`p_max / p_second`) to catch close
  runners-up; pair open-ended choices with a companion `Noul` so poor fits are rejected instead of forced.
- **`Score`:** check `confidence` first to catch bimodal splits across distant levels before reading `score` or target
  level probabilities.

### 6. Label-Free Verification Before Training

- Before collecting labels or fitting weights, run `PermuteChoice` (via `OrderedMap`) to detect option-order flips and
  run repeated self-consistency checks on unlabeled logs.
- Fix ambiguous `instructions` or `not_for` boundaries when checks show flips or instability.

### 7. Lean State and Untrusted Input

- Pre-filter candidates in Go (SQLite FTS, codegraph slices, diff hunks) before building `state`; irrelevant context
  degrades accuracy.
- Screen untrusted web pages, issues, or third-party repo text in `state` with an explicit `prompt_injection` `Noul`
  before acting on retrieved content.

### 8. R40 Fail-Open, Loopback, Explicit Wiring

- Fail open per R40: a `nil` client, HTTP error, decode error, or timeout must fall back to deterministic Go behavior and
  never block, deny, or stall a hook or dispatch.
- Restrict endpoints to loopback HTTP (`127.0.0.1` / `localhost` / `::1`) without user info or fragments.
- Remote tailnet machines (when `open-jev-serve` runs only on Mac Studio) keep `jev.Client` loopback-only by setting
  `CLAUDE_JEV_UPSTREAM` (process env or `claude-code vault set --env CLAUDE_JEV_UPSTREAM <tailnet-url>`) so the local
  `claude-code gateway proxy` forwards loopback `/v1/systemone` and `/health` with a `200 ms` dial timeout and `15 s`
  circuit-breaker cooldown (failing open in `<1 ms` when Mac Studio is unreachable).
- Wire `jev.Client` and registries through explicit constructors; never read ambient environment variables to enable or
  redirect Jev.
- Machine-local hook and review opt-in lives in `state/providers/jev.json`, managed by
  `claude-code gateway jev [on|off|status]` (default modules `remember,spawn,review`; `guide` stays on deterministic
  lexical/path recall). Every opted-in client attaches a live skip check against `state/providers/training.json` so
  active local training pauses calls immediately without dialing loopback.
