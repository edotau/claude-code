---
scope: harness
paths:
  - "internal/platform/jev/**"
  - "internal/assets/decisions/**"
  - "internal/provider/routing/classify/**"
  - "internal/hooks/**"
  - "internal/flow/review/**"
---

# System One and Jev Rules

Enforceable Go rules for calling Open-Jev (`/v1/systemone`) via `internal/platform/jev`. Architecture and formulas:
[docs/reference/system-one.md](../docs/reference/system-one.md).

## 1. Go Owns Deterministic Work

- Keep control flow, arithmetic, counting, date and line-number math, regex extraction, schema validation, and side
  effects in Go.
- Call Jev only when unstructured text requires classification, ranking, or predicate judgment.

## 2. Structured Contracts (`EntryType`)

- Pass structured JSON objects for `state`, `instructions`, and `criteria` (`EntryType`), never interpolated prose
  templates.
- Write `instructions` with `question`, `inspect` or `compare`, and `focus`, pointing at exact state fields using
  backticked paths (for example, `` `brief.scope` `` or `` `diff.hunk` ``).
- Give every `Choice` option and every `Noul` `true`/`false` branch contrastive `criteria` with shared `what`,
  `not_for`, and `examples` keys.

## 3. Atomic Fan-Out and Go Composition

- Split broad judgments into independent atomic questions and send them in one batched `client.Ask(...)` call so all
  questions share one prefix-cached `state`.
- Never let one model output feed another in the same request; compose returned probabilities in Go using explicit rules,
  weighted sums, or small classical models.

## 4. Centralized Contracts and Thresholds

- Define every question contract and threshold in `internal/assets/decisions/defaults.json` and load it through
  `jev.LoadRegistry(assets.DecisionDefaults())`.
- Never embed raw question strings, criteria maps, or threshold magic numbers at call sites.

## 5. Type-Specific Thresholding

- **`Noul`:** branch with `NoulBand` across three bands — yes (`>= yesMin`, default `0.7`), no (`<= noMax`, default
  `0.3`), and uncertain (`noMax..yesMin`, default to a safe fallback or escalate).
- **`Choice`:** gate on `TopProb()` scaled to action risk and check `Margin()` (`p_max / p_second`) to catch close
  runners-up; pair open-ended choices with a companion `Noul` so poor fits are rejected instead of forced.
- **`Score`:** check `confidence` first to catch bimodal splits across distant levels before reading `score` or target
  level probabilities.

## 6. Label-Free Verification Before Training

- Before collecting labels or fitting weights, run `PermuteChoice` (via `OrderedMap`) to detect option-order flips and
  run repeated self-consistency checks on unlabeled logs.
- Fix ambiguous `instructions` or `not_for` boundaries when checks show flips or instability.

## 7. Lean State and Untrusted Input

- Pre-filter candidates in Go (SQLite FTS, codegraph slices, diff hunks) before building `state`; irrelevant context
  degrades accuracy.
- Screen untrusted web pages, issues, or third-party repo text in `state` with an explicit `prompt_injection` `Noul`
  before acting on retrieved content.

## 8. R40 Fail-Open, Loopback, Explicit Wiring

- Fail open per R40: a `nil` client, HTTP error, decode error, or timeout must fall back to deterministic Go behavior and
  never block, deny, or stall a hook or dispatch.
- Restrict endpoints to loopback HTTP (`127.0.0.1` / `localhost` / `::1`) without user info or fragments.
- Wire `jev.Client` and registries through explicit constructors; never read ambient environment variables to enable or
  redirect Jev.
