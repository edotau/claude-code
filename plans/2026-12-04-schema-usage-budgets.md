# Plan: Usage, cost and budget schema (usage record, price, limit, hold, ledger, context)

Suggested slug: schema-usage-cost-budgets

Date: 2026-12-04. Snapshot: `6b3960350` (line numbers drift; type and function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Design only. No code changes, no tasks yet (approval stop 1 covers sections 0–8). Paths are relative to
`/Users/edotau/.claude/`; `I/` = `internal/`. Sibling catalogs are cited as **ORCH** (`2026-12-04-schema-orchestration.md`),
**ACCESS** (`2026-12-04-schema-access.md`), **MEMHOOK** (`2026-12-04-schema-memory-hooks.md`). Their types are used by
name: `Trace`, `RunID`, `OrderKey`, `StageKey`, `StepKey`, `DispatchID`, `HopRef`, `Dispatch`, `Hop`, `Envelope`,
`Completion`, `Budget`, `ErrorKind`, `DispatchStatus`, `WorkStatus`, `Caps`, `Limits`, `Spent` (ORCH);
`AgentID`, `ProviderID`, `ProfileID`, `LoginID`, `ModelID`, `RouteID`, `Billing` (ACCESS); `session.ID`,
`SessionRecord`, `hooktelemetry.Run` (MEMHOOK). Nothing here defines a second `Usage`, `Trace` or status enum.

## Context

**Goal.** Owner, 2026-12-04: "one schema all the way through"; "I want to know every schema and type value to be
defined and that I can follow through a DAG"; "what Markdown or YAML you would consider and why"; the key is
"reusability". Vendor SDKs normally cost API tokens, so the harness drives vendor CLIs against Databricks serving
endpoints and subscription logins; what each run costs, on which account and billing kind, has to be answerable.

**Out of scope.** Quota windows and rotation state (`quota.json`: the routing catalog, in progress); hook time
budgets (`Spec.Budget`, MEMHOOK); recall budgets (MEMHOOK); latency statistics kept in the same ledger rows
(`tokenledger.LatencyStats`: routing reads them, the columns stay).

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| One usage struct exists | **Wrong** | 9 shapes: `wire.Usage` (`I/agent/wire/envelope.go:535`), `tokenledger.Entry` (`I/platform/tokenledger/store.go:21`), proxy `ledgerUsage` (`I/proxy/server/usage.go:35`), `transcript.ModelUsage` (`I/dev/transcript/usage.go:21`), `transcript.Usage` (`:246`, context tokens), `usage.tokenMix` (`I/dev/usage/agents.go:55`), `usage.costRow` (`cost.go:27`), `tokenledger.tally` (`store.go:167`), driver locals (`usageTokens`, `piUsage`, `geminiUsage`, `codexTokenUsage`) |
| Every model call is recorded | **Wrong** | the proxy writes a row only for a metered row with non-zero counts (`usage.go:211-217`); `metered` is `auth != cli`, so every own-login route (Claude subscription, Copilot, ChatGPT, agy) writes nothing; a direct launch never reaches the proxy |
| A ledger row traces to a stage or plan task | **Wrong** | `Entry` carries `session` and `dispatch` only (`store.go:27-29`) |
| A dispatch record holds everything the dispatch spent | **Wrong** | "the budget counts every attempt, the record only the last" (`I/agent/ask/armretry.go:90`); `wire.Hop` has no usage field (`envelope.go:600-614`) |
| Cost is computed once | **Wrong** | stamped at write with the then-current price (`usage.go:277-289`), recomputed at report time from the current tables, ignoring the stamp (`I/dev/usage/cost.go:57-65`) |
| A price has an effective date | **Wrong** | `providers.Price` is five rates (`I/routing/providers/cost_options.go:26-32`); `Options.Prices` is `map[model]Price` |
| Tiered list prices are applied | **Wrong** | `catalog.TierPrice` is stored (`I/routing/catalog/prices.go:56-62`); `ListPrice` returns the base tier and only for provider `databricks` (`:162-169`) |
| Billing kind is one enum on the route | **Wrong** | `router.Bill*` strings (`I/routing/router/state.go:40-44`); `usage.billing.Mode` is `subscription` or `api` (`I/dev/usage/usage.go:45-48`); `metered(p)` is a third rule (`usage.go:211`); `DefaultBilling` makes every non-key row `subscription`, Databricks oauth rows included (`I/routing/router/pinned.go:82-88`), while the proxy prices them per token |
| "What stopped this run" is one enum | **Wrong** | `retry.Budget` 7 values (`I/agent/retry/budget.go:12-21`); `Record.Cutoff` 5 values (`I/agent/budget.go:138-144`); `contract.Reason` 6 (`I/platform/contract/contract.go:90-97`); proxy refusal `spend-cap` (`I/proxy/sessiontoken.go:30`); width and depth refusals carry no kind (`I/agent/record_read.go:88`, `record.go:1129`) |
| A reserve-then-settle budget exists | **Wrong** | `I/proxy/reserve.go` reserves proxy **slots** for a team (`slotID`, `EnsureTeam`), not money or tokens; the spend cap compares settled ledger rows only (`I/proxy/server/handlers.go:513-533`). ACCESS's Target-shape row "Budget reserve-then-release already exists" cites that file and does not hold |
| A spend-cap stop is told apart from an exhausted account | **Wrong** | the proxy answers 402 (`handlers.go:535-538`); `KindForStatus(402)` is `KindQuota` (`I/agent/retry/retry.go:245`); `git grep RefusalSpendCap -- I/agent I/driver` is empty. Whether the router then holds the account was not traced |
| Context use and spend are separate figures | Holds, loosely | `transcript.LastUsage` (`usage.go:252`), `RecordWindow` (`:361`), `Envelope.ContextWindow` (`envelope.go:102`); no record holds "used" for a dispatch |
| Ledger timestamps are UTC | **Wrong** | `Ts: now` with `now := time.Now()` (`usage.go:224-228`); the newest live line reads `"ts":"2026-12-04T03:51:46.624064-05:00"` |
| The proxy knows which hop and stage a call belongs to | **Wrong** | it knows the dispatch id from the `/d/<id>` path segment (`I/proxy/server/netguard.go:242`, `usage.go:226`) and nothing below or above it |
| One price shape | **Wrong** | three: `providers.Price` (5 rates), `catalog.ModelPrice` (+ tiers), `router.Price{in, cached_in, out}` (`I/routing/router/table.go:123-128`) scored by `blended` = (3·in + out)/4 (`pick.go:635`) |
| sqlite is available for a queried store | Holds | `I/platform/sqlite` (`Open`, `Tx`, `Version`, `Migrate`); used by `state/memory.db` and the audit queue |
| The ledger is large enough to need an index | Holds | `state/usage/ledger.jsonl`: 268,243 rows, 75.5 MB (measured 2026-12-04); `usage --cost` decodes every row (`tokenledger.Read`, `store.go:66`) |
| Schema names are registered | Holds | `usage-ledger` v1 Log (`store.go:278`), `model-prices` v1 Cache (`prices.go:32`), `quota` v0 Derived (`state.go:648`), `oauth-usage-cache` v1 (`I/dev/usage/claude.go:452`), `transcript-summary` v2 (`I/dev/transcript/summary_cache.go:150`), `dispatch-record` (`I/agent/record.go:35`), `audit` (`I/platform/audit/audit.go:235`) |

**Approaches.**

- DECISION: one `Usage` value type in a stdlib-only package (`meter`), embedded at every level; one `UsageRow`
  as the only persisted usage record; levels above the dispatch store nothing and are computed by query.
- DECISION: the append log stays the record of truth and stays lock-free on the proxy's request path; a sqlite
  index beside it answers queries. Rejected: sqlite as the proxy's write target (a busy database would make a
  model call wait: a new wait, R40). Rejected: JSONL only (every report decodes 268k rows).
- DECISION: limits are data (`Limit{kind, scope, unit, max, action}`); the enum that names what stopped a run is
  ORCH's `Budget`, extended and moved one package down so `Usage`, `Limit` and `Trace` can share it. A limit above
  the dispatch level is `action: report` unless the owner decides otherwise (D5).
- DECISION: reserve-then-settle is specified as records (`Hold`) the proxy writes; letting holds count toward the
  existing spend cap changes when that cap fires and is therefore a decision (D6), not part of the design.
- Rejected: a cost field per level kept in step by writers (run, order, stage totals in `run.json`) — five
  writers for one number; the dispatch record keeps the only snapshot.

## 0. Inventory as found

### 0.1 Types

| Type | Where | Fields / values |
| --- | --- | --- |
| `wire.Usage` | `I/agent/wire/envelope.go:535-542` | `input_tokens` (uncached), `cache_creation_tokens`, `cache_read_tokens`, `output_tokens`, `cost_usd` float64 ("claude, agy"); `Total()` all four (`:545`), `Spent()` without cache reads (`:550`) |
| `wire.Transport` | `envelope.go:617-624` | `attempts`, `retries`, `retry_statuses`, `first_event_ms`, `max_gap_ms`, `proxy` |
| `wire.StoppedAt` | `envelope.go:127-131` | `event`, `tool_calls`, `text_bytes` |
| `wire.Envelope` usage fields | `envelope.go:99,102` | `usage *Usage`, `context_window int`; `budget_kind`, `stopped_at`, `lane`, `changed` stamped by `Record.stampBudget` (`I/agent/budget.go:113-118`) |
| `wire.Event` | `I/agent/wire/event.go:28,55` | type `usage` carries cumulative `*Usage`; dropped from the log and stream |
| `wire.budgetRecord`, `DispatchUses`, `SpentBy` | `I/agent/wire/budget.go:15-60` | reads `id`, `parent`, `usage`, `activity.usage` of every dispatch record stamped at or after the root |
| `retry.Budget` | `I/agent/retry/budget.go:10-21` | `""`, `deadline`, `idle`, `output`, `context`, `tokens`, `cost`, `contract`; `BudgetOf`, `IsBudget`, `WithBudget`; `AdmissionError` (a slot wait, not a budget) |
| `agent.Record` usage fields | `I/agent/record.go:62,82,91-92,116-120,125-127` | `cutoff`, `billing_key` (`Account`), `activity`, `tool_stats`, `max_depth`, `max_children`, `max_tree_tokens`, `overlay *StoredOverlay`, `usage *wire.Usage`, `budget_kind`, `stopped_at`, `changed` |
| `agent.Activity` | `I/agent/run.go:1104-1109` | `usage`, `tools`, `tool_ms`, `last`; saved every 2 s (`activityEvery`) |
| `agent.ToolStat` / `ToolStats` | `run.go:1030-1037` | per tool name: `calls`, `errors`, `ms` |
| `agent.StoredOverlay` | `I/agent/ancestry.go:340-354` | `maxChildren`, `maxTreeTokens`, `maxDepth`, `budgetUSD`, `budgetCredits` (+ route keys) |
| Cutoff constants | `I/agent/budget.go:138-144` | `deadline`, `stall`, `idle`, `cancelled`, `auth-retry` |
| Dispatch caps | `I/agent/record_read.go:30-35`, `record.go:222`, `I/routing/agentconfig/overlay.go:38,56-62,566-569,600-602,828-841` | children 8, tree tokens 20,000,000, depth 5; env `HARNESS_DISPATCH_MAX_{CHILDREN,TREE_TOKENS,DEPTH}`; overlay `maxChildren`, `maxTreeTokens`, `maxDepth` (`*int`, smaller positive wins), `budgetUSD` (`*float64`, claude only, > 0), `budgetCredits` (`*int`, copilot only, ≥ 30) |
| `ErrTreeBudget`, `claimLimitedRecord`, `dispatchTreeUsage` | `record_read.go:63-98,141-171` | refuses a **new child** when the root's tree spent ≥ cap (`Usage.Total()`, records without usage counted as `unknown`); never stops a running dispatch |
| `tokenFeed`, `tokenledger.Follower` | `I/agent/idletimeout.go:130-186`, `store.go:108-157` | ledger growth for a dispatch id counts as a sign of life for the idle watch |
| `contract.Limits` / `Spent` / `Use` | `I/platform/contract/contract.go:211-215,238-241`, `budget.go:33-36` | `depth`, `tokens`, `leaves`; `tokens`, `leaves`; `ID, Parent, Tokens` |
| contract budgets | `budget.go:6-30`, `validate.go:12-17` | function and test-repair 400,000 tokens / 6 leaves; file and task 2,000,000 / 12; `MaxDepth` 2; `BudgetNotice` text; `LeavesSpent`, `TokensSpent`, `FailReason` |
| `contract.Reason` | `contract.go:90-97` | `limit`, `term`, `owner-dead`, `cancelled`, `deadline`, `unreadable` |
| `providers.Price` | `I/routing/providers/cost_options.go:26-40` | `input`, `output`, `cache_read`, `cache_write`, `cache_write_1h` in USD per million tokens; `USD(...)`; max rate 1,000,000; null rates refused |
| `Options.Prices`, `OwnerPrice` | `cost_options.go:43-51,107-123` | `map[model id]Price` on a provider row; lookup by `models.ModelKey` |
| `providers.SpendCap` | `I/routing/providers/routing.go:132-152` | `sessionUSD`, `dayUSD` (`*float64`, nil = off, (0, 1,000,000]) under registry `routing.spendCap` |
| `catalog.Prices` / `ModelPrice` / `TierPrice` / `PriceReport` | `I/routing/catalog/prices.go:56-92` | provider → model → `{priced, input, output, cache_read, cache_write, tiers[{over,…}], context, max_output, status}`; source OpenCode's models.dev snapshot |
| `router.Bill*` | `I/routing/router/state.go:40-44` | `subscription`, `credits`, `free`; `DefaultBilling` (`pinned.go:82-88`); `RouteTable.Billing map[account]string` (`table.go:138`); `Candidate.Billing`, `Cell.Price` (`pick.go:37-46`, `table.go:130-135`) |
| `router.Price`, `blended` | `I/routing/router/table.go:123-128`, `pick.go:635` | `in`, `cached_in`, `out` USD per million tokens on a route cell; the pick's price dimension |
| billing table | `I/assets/router/table.json` key `billing` | account → kind, e.g. `anthropic·ultra: subscription`, `github·copilot: credits`, `opencode·go: subscription` |
| `Provider.APIKeyAuth` | `I/routing/providers/providers.go:120-123` | true when the row has a header style; the test behind `DefaultBilling` and `usage.billing` |
| `router.Entry` (quota) | `state.go:55-80` | `used_pct`, `window`, `resets_at`, `exhausted_until`, `reason`, `seen`, `checked`, … (routing catalog) |
| `tokenledger.Entry` | `I/platform/tokenledger/store.go:21-48` | `schema`, `ts`, `profile`, `provider`, `agent`, `session`, `dispatch`, `model`, `requested`, `asked_model`, `call`, `route`, `input`, `output`, `cache_read`, `cache_write`, `cache_write_1h`, `first_ms`, `total_ms`, `cost_usd` |
| `tokenledger` readers | `store.go:66,124,185,194`, `latency.go:42` | `Read`, `Follower.Next`, `SessionTotals`, `SpendTotals` (local day), `LatencyStats` |
| proxy `callKind` | `I/proxy/server/usage.go:292-302` | `messages`, `messages_tiny`, `count_tokens`, `responses`, `chat`, `gemini`, `other` |
| proxy scrapers | `usage.go:99-208`, `passthrough.go:814-823` | `scrapeAnthropicUsage`, `scrapeChatUsage`, `scrapeLastUsage`, `scrapeGeminiUsage`, `scrapeUsage` (Responses keys `input_tokens`, `output_tokens`, `input_tokens_details`) |
| ledger write sites | `server.go:715`, `passthrough.go:511`, `http.go:365,387`, `advisor.go:255`, `websearch.go:214,793` | seven callers of the one `logLedgerUsage` |
| retry sum | `I/agent/ask/armretry.go:90,192-193` | `a.spent += res.Usage.Total()` per try; handed to the contract settle as `Usage{InputTokens: a.spent}` |
| contract notice reader | `I/hooks/pi/piguard.go:105-111` | adds `BudgetNotice` to a pi tool result when `LeavesSpent` or `TokensSpent` |
| two tree sums | `I/agent/wire/budget.go:50-60` vs `record_read.go:164-168` | the contract sum counts a running record's live `activity.usage`; the tree cap counts a record without final usage as `unknown` |
| spend cap check | `I/proxy/server/handlers.go:513-578`, `server.go:350`, `advisor.go:248`, `websearch.go:147-153` | 402 with header `spend-cap` on every hop; `capLadder` drops metered rows first; fails open on a ledger read error |
| `usage.Budget` / `databricks.BudgetSpend` | `I/dev/usage/cost.go:153-179`, `I/dev/databricks/api.go:191-198` | a workspace budget's `spend`, `limit`, scope, period; display only, `WARNING` at 80 % |
| `usage.quota` | `I/dev/usage/provider_quotas.go:35-53` | provider, account, plan, window, used and left percent, used and limit credits, resets, unit (`USD` or credits) |
| `usage.agentUsage` / `agentModel` / `tokenMix` / `dailyBucket` | `I/dev/usage/agents.go:31-82` | per agent CLI totals from its own store |
| `usage.ledgerAgg`, `swapAgg`, `costRow`, `billing`, `document` | `provider_quotas.go:404-452`, `cost.go:27-34`, `usage.go:30-63` | report shapes |
| `transcript.ModelUsage`, `FileSummary`, `Response`, `UsageAggregate` | `I/dev/transcript/usage.go:21-160` | per model int64 counts; `PeakInputTokensPerMin` |
| `transcript.Usage`, `LastUsage`, `Window`, `RecordWindow`, `RecordedWindow` | `usage.go:246-383` | context tokens of the newest main-chain assistant record; window per session in `state/harness/context/<sid>` (a bare integer) |
| `transcript.ContextReport` | `I/dev/transcript/context.go:16-43` | per source bytes and tokens (`bytes/4` rounded up) |
| status line total | `I/cli/ui/statusline/statusline.go:499-516` | `total_input_tokens + total_output_tokens` of the payload plus this session's ledger tokens; `+` while a dispatch runs |
| status line `input` | `I/cli/ui/statusline/statusline.go:34-62` | `context_window{context_window_size, total_input_tokens, total_output_tokens, used_percentage}`, `rate_limits.seven_day`, `cost{total_duration_ms, …}`, `exceeds_200k_tokens` |
| `hooktelemetry` rows | `I/hooks/hooktelemetry/write.go` | hook duration against a time budget (MEMHOOK owns `hooktelemetry.Run`); no token or money field |
| `audit.Event` | `I/platform/audit/audit.go:24-64` | 19 actions; none for a budget stop or a price change |
| Copilot SDK | `I/driver/copilot/sdk/sdk.go:89-90,479-485,547-553`, `sdk_types.go:23,124` | `SessionLimits.MaxAiCredits`, `SessionLimitsExhausted{UsedAiCredits, MaxAiCredits}`, `AssistantUsageData`, model `Billing.Multiplier` |

### 0.2 Id formats

| Id | Format | Where |
| --- | --- | --- |
| dispatch | `<stamp>-<agent>` | ORCH §1.1 |
| ledger row | none; identity is the line | `store.go:56-63` |
| session on a ledger row | header `X-Claude-Code-Session-Id` | `usage.go:218` |
| account key | `<provider>·<profile>` | `providers.Provider.Account()`; `Record.Account` JSON `billing_key` |
| price key | model id in any spelling, compared by `models.ModelKey`; a `<profile>:` prefix stripped | `cost_options.go:44`, `cost.go:68-74` |
| day | local `YYYY-MM-DD` | `dayKey` (`store.go:199`) |
| transcript response | `message.id` (last line wins) | `usage.go:82-108` |

### 0.3 Files

| Path | Format | Schema | Writer |
| --- | --- | --- | --- |
| `state/usage/ledger.jsonl` | JSONL | `usage-ledger` 1 | proxy (`logLedgerUsage`) |
| `state/harness/dispatch/<id>.json` | JSON | `dispatch-record` | the dispatch |
| `state/harness/contract/<id>.json` | JSON | `contract` | transition functions |
| `state/harness/router/prices.json` | JSON | `model-prices` 1 (Cache) | `models learn` |
| vault overlay `providers` → `<row>.options.prices`, `routing.spendCap` | bbolt value (JSON) | vault 8 | `configure` |
| `state/harness/quota.json` | JSON | `quota` 0 | router, `usage` |
| `state/harness/cache/claude-oauth-usage.json` | JSON | `oauth-usage-cache` 1 | `usage` |
| transcript summary cache | JSON | `transcript-summary` 2 | `usage` |
| `state/harness/context/<session>` | bare integer | none | status line (`RecordWindow`) |
| status line stamp files (`context`, `ledger`) | text | none | status line (`fileMemo`) |
| `state/harness/agent/cutoffs.json` | JSON | not read here | dispatch retry |
| `state/harness/audit.jsonl` | JSONL | `audit` | `audit.Log` |

## 1. Type catalog

Notation: `field  GoType  req|opt — meaning`. JSON keys are the field names shown. Token counts are `int64`. Money is
`int64` micro-USD (D1): `tokens × rate in USD per million tokens` is micro-USD with no division.

### 1.1 Ids (`meter/ids.go`, `ledger/ids.go`)

| Type | Format | Example | Parent | Replaces |
| --- | --- | --- | --- | --- |
| `CallID` | `c-<stamp>-<6hex>`, minted by whoever observes the call | `c-20261204T081502.431-9af3c1` | `HopRef`, else `session.ID` | none (a ledger line has no id) |
| `RowID` | `<Source>:<source key>`; unique in the ledger | `proxy:c-20261204T081502.431-9af3c1`, `transcript:claude/msg_01ABC`, `stream:20261204T081502.117-codex#h2` | — | none |
| `HoldID` | equals the `CallID` it reserves for | same | `CallID` | none |
| `PriceRef` | `<PriceSource>:<ProviderID>/<model key>@<YYYY-MM-DD>` | `owner:databricks/claude-sonnet-4-5@2026-11-01` | `ProviderID`, `ModelID` | `Options.Prices` map key; `prices.json` provider and id keys |
| `LimitRef` | `<Scope>:<subject>#<Budget>` | `stage:run-20261204T081500.000-3fa2c1/2.1/execute#tokens`, `day:2026-12-04#spend` | the scope's id | none |
| `Day` | `YYYY-MM-DD` in the ledger's zone (D9) | `2026-12-04` | — | `dayKey` |

### 1.2 `meter.Usage` — the one usage value

Replaces `wire.Usage`, `ledgerUsage`, `transcript.ModelUsage`, `usage.tokenMix`, `tokenledger.tally`, the count
columns of `tokenledger.Entry` and `usage.costRow`, and every driver-local usage struct. ORCH lists `usage *Usage`
on `Completion`, `Dispatch` and `Envelope` as "unchanged shape"; this is that type, extended: the four v1 JSON keys
keep their names, the rest is new.

| Field (JSON) | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `input_tokens` | `int64` | req | uncached input only |
| `cache_creation_tokens` | `int64` | opt | every cache-write token, 5-minute and 1-hour |
| `cache_creation_1h_tokens` | `int64` | opt | the 1-hour share; ≤ `cache_creation_tokens`; 0 when the vendor does not split |
| `cache_read_tokens` | `int64` | opt | |
| `output_tokens` | `int64` | req | everything the model produced, reasoning included |
| `reasoning_tokens` | `int64` | opt | the share of `output_tokens` the vendor labelled reasoning; 0 = not reported. Never added to a total |
| `calls` | `int` | opt | model calls this value sums; 1 on a call row; 0 = unknown (a stream that reports only a total) |
| `spend` | `Spend` | opt | see 1.3; zero value = nothing known |

Methods: `Total()` = input + cache creation + cache read + output (today's `Total`); `Fresh()` = `Total()` minus
cache reads (today's `Spent`, renamed because "spent" now means money); `Add(o Usage) Usage` (returns a new value);
`IsZero()`.

Reasoning today: opencode reports `tokens.reasoning` apart from `output` and the driver adds them
(`I/driver/opencode/stream.go:198`); agy `thinking_tokens` (`I/driver/gemini/gemini.go:911`); the Gemini wire
`thoughtsTokenCount` (`usage.go:152,167`); pi reports `reasoning` already inside `output` (`I/driver/pi/stream.go:98`).
Claude, codex and copilot paths read no reasoning count.

### 1.3 `meter.Spend` — money and credits

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `usd_micros` | `int64` | opt | what the calls are charged, in micro-USD; 0 on `subscription` and `free` rows |
| `shadow_micros` | `int64` | opt | what the same tokens would cost at the price row, kept when `usd_micros` is 0 by billing rule (D4) |
| `credits_nano` | `int64` | opt | vendor credits in nano units (Copilot's `total_nano_aiu`); 0 elsewhere |
| `basis` | `CostBasis` | req when any amount is set | how the amount was obtained |
| `unpriced_calls` | `int` | opt | calls with tokens and no price row; a sum with `unpriced_calls > 0` is a lower bound |

`CostBasis`:

| Value | Meaning |
| --- | --- |
| `reported` | the vendor stream stated the amount (claude `total_cost_usd`, opencode `part.cost`, pi `cost.total`, Copilot `total_nano_aiu`) |
| `owner` | tokens × the owner's price row |
| `list` | tokens × the list price row (models.dev snapshot) |
| `included` | billing is `subscription` or `free`: no marginal charge; `shadow_micros` may hold the equivalent |
| `unknown` | tokens are known, no price row exists |
| `mixed` | a roll-up of rows with different bases (never on a call row) |

Replaces `Usage.CostUSD`, `Entry.CostUSD`, `costRow.USD` (NaN for unknown), `costRow.List`, `costRow.Unpriced`,
`agentModel.CostUSD`, `sqliteTotalsRow.CostUSD`.

### 1.4 `Billing` (ACCESS T35, reused) and `Unit`

`Billing` stays ACCESS's enum; this area fixes what each value means for cost:

| Value | Meaning | Cost rule | Evidence today |
| --- | --- | --- | --- |
| `subscription` | a plan window already paid for | `usd_micros = 0`, `basis: included`; the plan's remaining share is a quota reading, not money | `BillSubscription`; price dimension scores it by headroom (`pick.go:604`) |
| `credits` | charged per use: per token (API key, Databricks serving) or per request unit (Copilot premium) | `usd_micros` from the price row, or `credits_nano` when the vendor bills in credits | `BillCredits`; `ResetFor` treats it as monthly (`state.go:628`) |
| `free` | a third-party endpoint with no charge | `usd_micros = 0`, `basis: included` | `BillFree` |

`usage.billing.Mode` `api` becomes `credits`. Where a row's billing comes from is D3.

`meter.Unit` — the unit of a limit or a price: `tokens`, `usd_micros`, `credits_nano`, `seconds`, `count` (children,
leaves, depth levels), `turns`.

### 1.5 `ledger.UsageRow` — the one persisted usage record

One row per observed unit of usage. Replaces `tokenledger.Entry`, `transcript.Response`, `turnRow`, and the rows the
`usage` verb builds from vendor stores (`codexSessionSummary`, `opencodeModelRow`, `copilotModelRow`).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `usage-ledger` 2 |
| `id` | `RowID` | req | dedup key |
| `at` | `time.Time` | req | RFC3339 UTC; when the call settled (today `ts`) |
| `grain` | `Grain` | req | `call` one model call · `hop` one route's total (a stream that gives no per-call split) · `turn` one transcript response |
| `source` | `Source` | req | `proxy` scraped from the upstream reply · `stream` the vendor CLI's own result events, written by the dispatch · `transcript` imported from a vendor's local store |
| `status` | `RowStatus` | req | `settled` final counts · `partial` the stream was cut and the counts are what completed (`completeCounts`) · `estimated` no counts arrived; the hold's estimate is recorded so the call is not invisible |
| `dispatch` | `DispatchID` | opt | the only trace key the proxy knows (the `/d/<id>` path segment); empty for an interactive session's own calls |
| `hop` | `HopRef` | opt | set by the dispatch on `stream` rows; on `proxy` rows only once the proxy can learn it (D16) |
| `trace` | `Trace` (ORCH) | index only | `plan`, `run`, `order`, `stage`, `round`, `step`, `attempt`, `root`: never in the log line; the index follower copies them from the dispatch record when it imports the row |
| `session` | `session.ID` (MEMHOOK) | opt | the interactive session the spend belongs to (the root launcher for a dispatch) |
| `agent` | `AgentID` | opt | |
| `provider` | `ProviderID` | req | |
| `profile` | `ProfileID` | req | the row that served (today `ProfileName()` falls back to `provider` for old lines) |
| `billing` | `Billing` | req | of the serving row at write time |
| `model` | `ModelID` | req | the model that served |
| `asked` | `*Asked` | opt | `{model string, profile ProfileID}` set only when another model or profile served; replaces `requested`, `asked_model`, `route` |
| `call_kind` | `CallKind` | opt | `messages`, `messages_tiny`, `count_tokens`, `responses`, `chat`, `gemini`, `other` (today `call`) |
| `usage` | `meter.Usage` | req | |
| `price` | `PriceRef` | opt | the row the amount was computed from; empty for `reported`, `included`, `unknown` |
| `hold` | `*HoldOutcome` | opt | `{est_micros, released_micros int64}` when a hold existed (1.8) |
| `first_ms`, `total_ms` | `int64` | opt | unchanged (routing's latency reads) |

### 1.6 Prices (`price` package)

**`price.Row`** — one effective-dated price. Replaces `providers.Price`, `catalog.ModelPrice`, `catalog.TierPrice`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `provider` | `ProviderID` | req | |
| `profile` | `ProfileID` | opt | set on an owner row for one account; empty = every profile of the provider |
| `model` | `string` | req | compared by `models.ModelKey` (any spelling) |
| `source` | `PriceSource` | req | `owner` the owner's table · `list` the models.dev snapshot · `vendor` a rate the vendor's catalog states (Copilot multiplier) |
| `unit` | `PriceUnit` | req | `usd_per_mtok` · `credits_per_call` |
| `rates` | `Rates` | req for `usd_per_mtok` | `{input, output, cache_read, cache_write, cache_write_1h float64}`; `cache_write_1h` 0 = same as `cache_write` (today's rule) |
| `tiers` | `[]Tier` | opt | `{over int64, rates Rates}`: applies when the call's prompt tokens pass `over` (D14) |
| `per_call` | `float64` | req for `credits_per_call` | the premium-request multiplier |
| `effective_from` | `Day` | req | first day the row applies; an undated legacy row reads as `0001-01-01` |
| `effective_to` | `Day` | opt | last day; empty = open |
| `note` | `string` | opt | where the number came from |

**`price.Table`** — `Lookup(provider, profile, model, at) (Row, bool)`: owner row for the profile, owner row for the
provider, vendor row, list row (the provider's, else the model vendor's: today's `ListRow` rule), each filtered by
date. `Cost(row, usage) Spend`.

Cost rule, in order:

1. `billing` is `subscription` or `free` → `usd_micros = 0`, `basis: included`; if the vendor reported an amount or a
   price row exists, it goes to `shadow_micros`.
2. The vendor reported an amount on a `credits` row → that amount, `basis: reported`.
3. A price row exists → `usd_micros = input×r.input + (cw − cw1h)×r.cache_write + cw1h×(r.cache_write_1h or
   r.cache_write) + cr×r.cache_read + output×r.output`, rounded half up; `basis` = the row's source.
4. Otherwise `basis: unknown`, `unpriced_calls = calls`.

Unknown for subscription logins, stated once: the marginal charge (none exists); how many tokens one percent of a
plan window is; use of the same plan from other devices; per-call rows (the vendor CLI talks to its own endpoint, so
usage arrives only as a stream total or a transcript). What is known: tokens per turn, the model, the vendor's own
cost figure when it prints one, and the window percentages the quota reading holds.

### 1.7 Limits and what stopped a run

**`meter.Budget`** — ORCH §1.10's enum, extended and moved from `orch` to `meter` (so `Limit` and `Completion` share
it without an import cycle). ORCH's eight values keep their meaning.

| Value | Meaning | Today |
| --- | --- | --- |
| `deadline` | the attempt's wall-clock limit | `BudgetDeadline`; `Cutoff deadline`; contract `Reason deadline` |
| `stall` | silent before any output | `Cutoff stall` (`ErrStalled`); ORCH added it |
| `idle` | silent after output or a tool call | `BudgetIdle`; `Cutoff idle` |
| `output` | the model's output token limit | `BudgetOutput` |
| `context` | the window overflowed again after the one re-pick | `BudgetContext` (`fallback.go:306`) |
| `tokens` | a token cap (scope says which: tree or contract) | `BudgetTokens`; contract `Reason limit` |
| `cost` | the agent's own money or credit cap | `BudgetCost` for `error_max_budget_usd` and Copilot credits |
| `turns` | the agent's own turn cap | **new value**; today folded into `cost` (`claude.go:296,720`) |
| `spend` | the harness's session or day spend cap | **new value**; today a 402 read as `ErrorKind quota` |
| `children` | live children per parent | **new value**; today a terminal refusal with no kind (`record_read.go:88`) |
| `depth` | nesting depth | **new value**; today a `UsageError` (`record.go:1129`) |
| `leaves` | a contract's sub-contract count | **new value**; today only `BudgetNotice` text and `Reason limit` |
| `contract` | read-only: old records | replaced on new writes by `tokens`, `leaves` or `deadline` with `scope: contract` (D7) |

The five new values name stops that already happen; none adds a stop.

**`meter.Scope`** — the level a limit or a roll-up applies to: `call`, `hop`, `dispatch`, `tree` (a root dispatch and
its descendants), `contract`, `step`, `stage`, `order`, `run`, `session`, `day`, `login` (a `LoginID`: vendor quota).

**`meter.Limit`** — one typed limit. Replaces the five overlay keys' ad-hoc pointers, `contract.Limits`, `SpendCap`,
the timeout constants as budget data, and persona `max_turns`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `kind` | `Budget` | req | the value recorded when it trips |
| `scope` | `Scope` | req | |
| `unit` | `Unit` | req | |
| `max` | `int64` | req | in `unit`; 0 = off |
| `measure` | `Measure` | opt, tokens only | `total` (cache reads counted: today's caps) · `fresh` (not counted) |
| `action` | `Action` | req | what reaching it does (below) |
| `enforcer` | `Enforcer` | req | `harness` · `proxy` · `vendor` (the CLI or SDK enforces a flag we pass) · `upstream` (the model API) |
| `source` | `LimitSource` | req | `default` · `registry` · `overlay` · `env` · `contract` · `stage` (authored on a workflow step) · `persona` |

`Action`:

| Value | Meaning | Used today by |
| --- | --- | --- |
| `report` | recorded and shown; nothing else happens | Databricks workspace budget line (`cost.go:159-179`) |
| `notice` | a line is added to the agent's tool results | contract tokens and leaves (`BudgetNotice`) |
| `refuse_new` | a new child or call is refused; running work continues | tree tokens, children, depth; spend cap (402 before the call) |
| `stop` | the running attempt is ended | deadline, stall, idle; vendor cost, credits and turn caps; output; context after the re-pick |

**`meter.LimitHit`** — the detail of a stop. Added beside ORCH's `budget Budget` on `Dispatch`, `Completion` and
`Envelope` as `limit *LimitHit`; `budget` equals `limit.kind`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `kind` | `Budget` | req | |
| `scope` | `Scope` | req | |
| `subject` | `string` | req | the id of the scope's node (`DispatchID`, `ContractID`, `session.ID`, `Day`, …) |
| `unit` | `Unit` | req | |
| `used`, `max` | `int64` | req | |
| `action` | `Action` | req | |
| `enforcer` | `Enforcer` | req | |
| `at` | `time.Time` | req | |

Replaces the numbers inside error strings (`ErrTreeBudget` text, the spend-cap 402 text, the Copilot credits text)
and `contract.Reason limit` without a number.

**Every limit that exists today, as `Limit` rows.**

| Today | kind | scope | unit | default | action | enforcer | Evidence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `--timeout`, overlay `timeout`, tools default | `deadline` | `dispatch` | `seconds` | 2700; 5400 frontier | `stop` | harness | `run.go:696-697`, `armretry.go:94` |
| first-output window | `stall` | `hop` | `seconds` | per agent | `stop` | harness | `engine.go:509,605` |
| `IdleLimit` | `idle` | `hop` | `seconds` | 900 | `stop` | harness | `engine.go:588`, `idletimeout.go:288` |
| model output cap | `output` | `call` | `tokens` | per model | `stop` | upstream | `httprunner.go:220`, `pi/stream.go:716` |
| window overflow | `context` | `call` | `tokens` | launched window | `stop` after one re-pick | upstream | `fallback.go:299-308` |
| `maxTreeTokens` | `tokens` (`total`) | `tree` | `tokens` | 20,000,000 | `refuse_new` | harness | `record_read.go:70-75` |
| `maxChildren` | `children` | `dispatch` | `count` | 8 | `refuse_new` | harness | `record_read.go:77-90` |
| `maxDepth` | `depth` | `tree` | `count` | 5 | `refuse_new` | harness | `record.go:1125-1129` |
| contract tokens | `tokens` (`total`) | `contract` | `tokens` | 400,000; cap 2,000,000 | `notice`, then fail reason `limit` | harness | `contract/budget.go:9-14,75-86` |
| contract leaves | `leaves` | `contract` | `count` | 6; cap 12 | `notice` | harness | `budget.go:70-72` |
| contract depth | `depth` | `contract` | `count` | 1 owner, 2 fleet | `refuse_new` | harness | `lifecycle.go:98` |
| `budgetUSD` | `cost` | `dispatch` | `usd_micros` | off | `stop` | vendor (claude `--max-budget-usd`) | `claude.go:112-113` |
| `budgetCredits` | `cost` | `dispatch` | `credits_nano` | off (≥ 30 credits) | `stop` | vendor (Copilot `MaxAiCredits`) | `sdk.go:89-90,483` |
| persona `max_turns` | `turns` | `dispatch` | `turns` | off | `stop` | vendor | `definition.go:228-229` |
| `spendCap.sessionUSD` | `spend` | `session` | `usd_micros` | off | `refuse_new` | proxy | `handlers.go:525` |
| `spendCap.dayUSD` | `spend` | `day` | `usd_micros` | off | `refuse_new` | proxy | `handlers.go:527` |
| Databricks workspace budget | `spend` | `login` | `usd_micros` | vendor-set | `report` | none (read-only) | `databricks/api.go:198` |
| plan quota windows | — (`ErrorKind quota`, not a `Budget`) | `login` | percent | vendor-set | vendor refuses; router holds | upstream | `state.go:55-61` |

`Caps` (ORCH) stays the wire shape of the three dispatch caps on a record; it is the projection of the three `Limit`
rows with scope `tree` and `dispatch`. `contract.Limits` stays the stored shape on a contract and is the projection of
its three rows. Both are read into `[]Limit` by one function each; neither gains fields.

**`meter.LimitState`** — a limit with its current reading (what the status line, a doctor row and a roll-up show):
`limit Limit`; `subject string`; `used int64`; `held int64` (open holds, 1.8); `state LimitLevel` (`under`, `warn`
at ≥ 80 %: today's `budgetWarning`, `reached`); `as_of time.Time`.

### 1.8 Hold — reserve before a call, settle after

**`ledger.Hold`** — a worst-case estimate recorded before a call is sent and closed when the call ends.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `usage-holds` 1 |
| `id` | `HoldID` (= `CallID`) | req | |
| `at` | `time.Time` | req | |
| `expires` | `time.Time` | req | `at` + the attempt's deadline; a hold past it is `expired` by any reader |
| `pid`, `pid_start` | `int`, `string` | req | the proxy process holding it (same liveness test as dispatch records) |
| `trace`, `session`, `profile`, `model`, `billing` | as `UsageRow` | | |
| `est` | `meter.Usage` | req | `input_tokens` = request body bytes / 4 rounded up (today's `EstimateTokens`), `output_tokens` = the request's `max_tokens` (0 when absent) |
| `est_micros` | `int64` | req | `est` at the price row, input priced at the dearest input rate (`cache_write`) |
| `status` | `HoldStatus` | req | `held`, `settled`, `released`, `expired` |
| `settled_micros` | `int64` | opt | the row's `usd_micros` once settled |

`HoldOutcome` on the settled `UsageRow`: `est_micros`, `released_micros = est_micros − usd_micros` (negative when the
call cost more than the estimate; the estimate has no tokenizer behind it).

What today's code already has for this: one choke point before every hop (`spendCapRefused`, `server.go:350`), the
parsed body with `max_tokens` (`isTiny`, `usage.go:364-372`), the price lookup (`ledgerCost`), and one settle function
(`logLedgerUsage`, seven call sites). What it lacks: an input estimate other than bytes/4; any hold store; a release on the paths that
write no row (zero counts return early at `usage.go:215`; a failed upstream writes nothing); a shared view across the
scoped proxy processes (`gateway proxy --serve --scope`). Recording holds needs no new refusal. Counting open holds in
the existing cap comparison makes that cap fire earlier than today: D6.

### 1.9 Context-window accounting (`meter.Context`)

Distinct from spend: spend sums every call; context is the size of the **last** prompt against the window.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `window` | `int64` | req | tokens the model was launched at (`route.Resolved.window`); 0 unknown |
| `used` | `int64` | req | input + cache read + cache creation of the newest main-chain call, plus its output (D15) |
| `peak` | `int64` | opt | largest `used` seen |
| `source` | `ContextSource` | req | `reported` the vendor stated it (Claude Code's status payload) · `usage` computed from the newest usage record · `estimate` bytes / 4 |
| `compactions` | `int` | opt | times the agent compacted (pi `compaction_end`) |
| `last_compaction` | `*Compaction` | opt | `{before, after int64, at}` |
| `at` | `time.Time` | req | |

`Pct()` = `used × 100 / window`, clamped. Replaces `transcript.Usage{Tokens, Model}`, the bare integer in
`state/harness/context/<sid>`, `Envelope.ContextWindow` (which moves to `route.Resolved.window`, ORCH §1.3), and the
status line's two stamp files. `transcript.ContextReport` (per-source share of the context) stays a report type and
gains nothing.

### 1.10 Quota reading (boundary with the routing catalog)

`QuotaReading` is the routing catalog's (`router.Entry`'s `used_pct`, `window`, `resets_at`, `exhausted_until`,
`reason`, `seen`). This area reads it for the status line's `7d:N%` and for the "subscription" column of a cost
report, and feeds it from `usage.quota`. It is listed so the subscription story is complete; no field is defined here.

### 1.11 Roll-up (`meter.Rollup`, computed, never stored above the dispatch)

| Field | Go type | Meaning |
| --- | --- | --- |
| `scope` | `Scope` | |
| `subject` | `string` | the node's id |
| `own` | `Usage` | usage of rows attached to this node directly |
| `tree` | `Usage` | `own` plus every descendant |
| `by` | `[]Slice` | optional breakdown: `{agent, provider, profile, billing, model, usage}` |
| `limits` | `[]LimitState` | limits whose scope is this node |
| `rows` | `int` | ledger rows summed |
| `complete` | `bool` | false when a descendant dispatch has no row and no stream usage |

Rules:

1. **Leaf.** A `UsageRow` is the only stored number. Per dispatch, sources never add across each other: rows are
   taken from the best source present — `proxy`, else `stream`, else `transcript` — so a proxied dispatch whose CLI
   also printed a total is counted once.
2. **Hop** = Σ its call rows. **Dispatch (attempt)** = Σ its hops, every try included. `Dispatch.usage` is a snapshot
   of that sum written at settle; `Hop.usage` (new field on ORCH's `Hop`) is its per-hop part.
3. **Step** = Σ its attempts (`Step.attempts`), failed ones included, plus the trees of sub-dispatches whose
   `Trace.root` is one of those attempts. **Stage** = Σ steps over all rounds. **Order** = Σ stages. **Run** = Σ orders.
4. **Session** = rows whose `session` is the id (its own calls and the dispatches it launched). **Day** = rows whose
   `at` falls on the day.
5. Token fields and `usd_micros`, `shadow_micros`, `credits_nano`, `calls`, `unpriced_calls` add. `basis` is the
   common value, else `mixed`. A sum with `unpriced_calls > 0` is shown as "at least".
6. A level never stores a number that cannot be recomputed from rows, except `Dispatch.usage` (the record must stand
   alone after the ledger rotates) and `runs/<RunID>/status.json`, which ORCH already defines as a rebuildable fold.

### 1.12 SQL (the index, `state/usage/ledger.db`, `user_version` 1)

```sql
CREATE TABLE usage_row (
  id            TEXT PRIMARY KEY,          -- RowID
  at            TEXT NOT NULL,             -- RFC3339 UTC
  day           TEXT NOT NULL,             -- Day, in the ledger zone
  grain         TEXT NOT NULL CHECK (grain  IN ('call','hop','turn')),
  source        TEXT NOT NULL CHECK (source IN ('proxy','stream','transcript')),
  status        TEXT NOT NULL CHECK (status IN ('settled','partial','estimated')),
  run           TEXT, plan TEXT, order_key TEXT, stage TEXT, round INTEGER, step TEXT,
  attempt       INTEGER, dispatch TEXT, root TEXT, hop INTEGER,
  session       TEXT,
  agent         TEXT,
  provider      TEXT NOT NULL,
  profile       TEXT NOT NULL,
  billing       TEXT NOT NULL CHECK (billing IN ('subscription','credits','free')),
  model         TEXT NOT NULL,
  model_key     TEXT NOT NULL,             -- models.ModelKey(model)
  asked_model   TEXT, asked_profile TEXT,
  call_kind     TEXT,
  input         INTEGER NOT NULL DEFAULT 0,
  cache_write   INTEGER NOT NULL DEFAULT 0,
  cache_write_1h INTEGER NOT NULL DEFAULT 0,
  cache_read    INTEGER NOT NULL DEFAULT 0,
  output        INTEGER NOT NULL DEFAULT 0,
  reasoning     INTEGER NOT NULL DEFAULT 0,
  calls         INTEGER NOT NULL DEFAULT 1,
  usd_micros    INTEGER NOT NULL DEFAULT 0,
  shadow_micros INTEGER NOT NULL DEFAULT 0,
  credits_nano  INTEGER NOT NULL DEFAULT 0,
  basis         TEXT NOT NULL CHECK (basis IN ('reported','owner','list','included','unknown')),
  unpriced      INTEGER NOT NULL DEFAULT 0,
  price_ref     TEXT,
  est_micros    INTEGER, released_micros INTEGER,
  first_ms      INTEGER, total_ms INTEGER
) WITHOUT ROWID;
CREATE INDEX usage_day      ON usage_row(day, profile, model_key);
CREATE INDEX usage_session  ON usage_row(session, at);
CREATE INDEX usage_dispatch ON usage_row(dispatch, hop);
CREATE INDEX usage_order    ON usage_row(plan, order_key, stage);
CREATE INDEX usage_run      ON usage_row(run, order_key);
CREATE INDEX usage_agent    ON usage_row(agent, day);

CREATE TABLE import_cursor (               -- one row per imported source file
  source TEXT NOT NULL, path TEXT NOT NULL,
  offset INTEGER NOT NULL, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL,
  PRIMARY KEY (source, path)
);

CREATE TABLE price_row (                   -- copy of the rows a cost was computed from
  ref TEXT PRIMARY KEY,                    -- PriceRef
  provider TEXT NOT NULL, profile TEXT, model_key TEXT NOT NULL,
  source TEXT NOT NULL CHECK (source IN ('owner','list','vendor')),
  unit   TEXT NOT NULL CHECK (unit   IN ('usd_per_mtok','credits_per_call')),
  input REAL, output REAL, cache_read REAL, cache_write REAL, cache_write_1h REAL, per_call REAL,
  tiers TEXT,                              -- JSON
  effective_from TEXT NOT NULL, effective_to TEXT
);

CREATE VIEW best_row AS                    -- roll-up rule 1: one source per dispatch
SELECT r.* FROM usage_row r
WHERE r.dispatch IS NULL OR r.source = (
  SELECT s.source FROM usage_row s WHERE s.dispatch = r.dispatch
  ORDER BY CASE s.source WHEN 'proxy' THEN 0 WHEN 'stream' THEN 1 ELSE 2 END LIMIT 1);
```

Queries the store must answer (each reads `best_row`):

| Question | Shape |
| --- | --- |
| per model | `GROUP BY provider, model_key` over a day range |
| per profile and billing kind | `GROUP BY provider, profile, billing` |
| per agent | `GROUP BY agent` (with `source` so unproxied agents are visible) |
| per plan task | `WHERE plan = ? GROUP BY order_key, stage` |
| per run, order, stage, step, dispatch, hop | `WHERE run = ?` and `GROUP BY` the level's columns |
| per day | `GROUP BY day` |
| per session | `WHERE session = ?` |
| unpriced share | `SUM(unpriced)`, `SUM(calls)` per profile |
| estimate quality | `SUM(est_micros)`, `SUM(released_micros)` per model |
| swaps | `WHERE asked_model IS NOT NULL GROUP BY profile, asked_model, model_key` (today `aggregateSwaps`) |

What the status line reads: `meter.Context` of the session (payload first, else the session's context file);
session input and output tokens and session and day `usd_micros` from the in-process tail fold over `ledger.jsonl`
(today's `sessionLedger`, unchanged mechanism, so a render never opens sqlite); the `7d` quota reading.
What the doctor row reads: day `usd_micros` against the day `Limit` (today's `spendCapStatus`), open holds, the
unpriced share of the last 7 days, and the index lag (`ledger.jsonl` size minus the proxy cursor's offset).

## 2. Carrier table

| Artifact | Path pattern | Format | Why | Single writer | Readers | Schema key |
| --- | --- | --- | --- | --- | --- | --- |
| Usage ledger | `state/usage/ledger.jsonl` | JSONL | append log; one `O_APPEND` write per call, no lock on the request path | proxy for `source: proxy`; the dispatch process for `stream`; `usage sync` for `transcript` (each writes whole lines with its own `source`, so `id` never collides) | index follower, status line tail fold, idle watch (`Follower`), cap check | `usage-ledger` 2 (v1 lines read through `Migrate`: `ts→at`, `cost_usd→usd_micros`, `basis: owner`) |
| Usage index | `state/usage/ledger.db` | sqlite | queried by six dimensions; rebuildable from the log | the follower (`usage sync`, run by the `usage` verb and doctor) | `usage`, doctor, `agents result`, plan reports | `usage-index` 1 (Store; `user_version`) |
| Holds | `state/usage/holds/<proxy pid>.jsonl` | JSONL | one file per proxy process, so no interleaving and no lock; a dead pid's file is expired by readers | that proxy | cap check, doctor | `usage-holds` 1 (Log; cleaned with its pid) |
| Dispatch record | `state/harness/dispatch/<DispatchID>.json` | JSON | ORCH's carrier; gains `usage` (all tries), `hops[].usage`, `limit`, `context` | the dispatch | roll-up fallback, `agents result` | `dispatch-record` 2 (ORCH) |
| Contract | `state/harness/contract/<id>.json` | JSON | ORCH's carrier; `limits` unchanged, `handback.spent` unchanged | transition functions | — | `contract` (ORCH) |
| List prices | `state/harness/router/prices.json` | JSON | machine-fetched snapshot; rebuilt by `models learn` | `models learn` | `price.Table` | `model-prices` 2 (rows gain `effective_from` = the snapshot date) |
| Owner prices | vault overlay `providers` → `<row>.options.prices`, edited as `prices.yaml` (§5.1) | YAML document over a vault value | hand-maintained numbers with their source and date; the store stays the vault because profile names are private and the repository is public | `configure prices` | `price.Table` | `schema` key in the document (`price-overlay` 1) |
| Limits (account) | vault overlay `providers` → `routing.spendCap` (unchanged keys) | JSON value | already there; two numbers | `configure routing` | proxy, doctor | vault 8 |
| Limits (dispatch) | overlay keys `maxChildren`, `maxTreeTokens`, `maxDepth`, `budgetUSD`, `budgetCredits`, `timeout` | overlay JSON (R36) | unchanged; no new key | caller | dispatch | overlay `schema` 2 |
| Limits (stage, order) | `limits:` in a workflow step's YAML block or an order file (§5.2) | YAML | authored beside the step it applies to | the author | runner (report), roll-up | workflow / `order-file` (ORCH) |
| Session context | `state/harness/sessions/<sid>/context.json` | JSON | one small mutable document per session; replaces a bare integer file | status line | Stop hook, status line | `session-context` 1 (Cache) |
| Quota | `state/harness/quota.json` | JSON | routing catalog | router, `usage` | status line, router | `quota` (routing) |
| Run status | `state/harness/runs/<RunID>/status.json` | JSON | ORCH's fold; may cache a `Rollup` per order | the run's owner | `plan status` | `run-status` (ORCH) |

New registrations: `usage-index`, `usage-holds`, `price-overlay`, `session-context`. Bumped: `usage-ledger` 1→2,
`model-prices` 1→2. No lock file, no wait and no refusal is added by any carrier.

## 3. DAG

### 3.1 Node and edge types

```mermaid
flowchart TD
  Reg[Registry profile<br/>ProviderID · ProfileID · Billing] -->|priced by| Price[price.Row<br/>PriceRef]
  Route[route.Resolved] -->|served by| Reg
  Stage[Stage<br/>StageKey] -->|has| Lim[Limit<br/>LimitRef]
  Stage -->|round n| Step[Step] -->|attempt k| Disp[Dispatch<br/>DispatchID]
  Disp -->|tries| Hop[Hop<br/>HopRef] -->|runs on| Route
  Hop -->|makes| Call[Model call<br/>CallID]
  Call -->|reserved by| Hold[Hold<br/>HoldID]
  Hold -->|settles into| Row[UsageRow<br/>RowID]
  Call -->|observed as| Row
  Price -->|costs| Row
  Row -->|appended to| Log[(ledger.jsonl)]
  Log -->|followed into| Idx[(ledger.db)]
  Row -->|sums to| HopU[Hop.usage] -->|sums to| DispU[Dispatch.usage]
  DispU -->|rolls up| StepR[Step] --> StageR[Stage roll-up] --> OrderR[Order] --> RunR[Run]
  Row -->|by session| Sess[Session roll-up]
  Row -->|by at| DayR[Day roll-up]
  StageR -->|read against| Lim
  Lim -->|reached| Hit[LimitHit] -->|recorded on| Disp
  DayR -->|read against| Cap[Limit day spend]
  Hop -->|last prompt| Ctx[Context<br/>used / window]
  Vendor[Vendor store or stream] -->|normalised| Row
```

| Edge | From → to | Typed as | Written by |
| --- | --- | --- | --- |
| priced by | profile → price row | `price.Table.Lookup` | — (read) |
| makes | hop → call | `UsageRow.dispatch` (+ `hop`, D16); the index adds `Trace` from the dispatch record | proxy, else the dispatch |
| reserved by | call → hold | `Hold.id = CallID` | proxy |
| settles into | hold → row | `UsageRow.hold` | proxy |
| costs | price row → row | `UsageRow.price` | whoever writes the row |
| sums to | row → hop → dispatch | roll-up rules 1–2 | the dispatch at settle |
| rolls up | dispatch → step → stage → order → run | `Trace` keys | computed |
| by session, by day | row → session, day | `session`, `at` | computed |
| read against | roll-up → limit | `LimitState` | computed |
| reached | limit → hit | `LimitHit` on the dispatch | the enforcer's reader |
| normalised | vendor record → row | §3.3 | `usageimport/<agent>` |

### 3.2 Worked example

Run `R` = `run-20261204T081500.000-3fa2c1`, order `2.1`, stage `execute`, step `1.main`, attempt 1 = dispatch
`D` = `20261204T081502.117-codex`. The stage carries one authored limit:
`{kind: tokens, scope: stage, unit: tokens, max: 400000, measure: total, action: report, source: stage}`.
Day limit from the registry: `{kind: spend, scope: day, unit: usd_micros, max: 5000000, action: refuse_new,
enforcer: proxy}`. All numbers are placeholders. Price row `P` = `owner:databricks/gpt-codex@2026-11-01`,
`usd_per_mtok`: input 3.00, cache_read 0.30, cache_write 3.75, output 15.00. Both profiles are `billing: credits`.

Hop `D#h1` runs on `codex@databricks·ws-1/gpt-codex`: call `c1` answers, call `c2` is cut by an upstream 5xx after a
partial stream, the hop fails `transient`. Hop `D#h2` runs on `codex@databricks·ws-2/gpt-codex`: call `c3` answers.

| # | Writer | Record | Values |
| --- | --- | --- | --- |
| 1 | proxy | `Hold c1` `held` | `est` input 45,000 (body 180,000 bytes / 4), output 8,000 (`max_tokens`); `est_micros` = 45,000×3.75 + 8,000×15 = 288,750 |
| 2 | proxy | `UsageRow proxy:c1` `settled`; hold → `settled` | input 12,000 · cache write 30,000 · cache read 0 · output 2,000 · `usd_micros` = 36,000 + 112,500 + 30,000 = **178,500** · `basis owner` · `price P` · `released_micros` 110,250 |
| 3 | proxy | `Hold c2` `held` | `est_micros` = 43,000×3.75 + 8,000×15 = 281,250 |
| 4 | proxy | `UsageRow proxy:c2` `partial`; hold → `settled` | input 2,000 · cache read 40,000 · output 500 · `usd_micros` = 6,000 + 12,000 + 7,500 = **25,500** · `released_micros` 255,750 |
| 5 | dispatch | hop `D#h1` ends `failed` (`transient`); `Hop.usage` | input 14,000 · cache write 30,000 · cache read 40,000 · output 2,500 · calls 2 · **204,000** |
| 6 | proxy | `Hold c3` `held` | `est_micros` = 46,000×3.75 + 8,000×15 = 292,500 |
| 7 | proxy | `UsageRow proxy:c3` `settled` | profile `ws-2` · input 14,000 · cache write 30,000 · output 3,000 · `usd_micros` = 42,000 + 112,500 + 45,000 = **199,500** · `released_micros` 93,000 |
| 8 | dispatch | hop `D#h2` ends `ok`; `Hop.usage` | calls 1 · **199,500** |
| 9 | dispatch | `Dispatch.usage` (snapshot at settle) | input 28,000 · cache write 60,000 · cache read 40,000 · output 5,500 · calls 3 · `Total()` 133,500 · `usd_micros` **403,500** · `basis owner` |
| 10 | dispatch | `Dispatch.context` | `window` 400,000 · `used` 47,000 (c3's prompt 44,000 + output 3,000) · `source usage` |

Roll-up, computed from `best_row` (the codex CLI's own `turn.completed` totals are a `stream` row for `D`; rule 1
leaves it out because `proxy` rows exist):

| Level | Subject | `tree` tokens | `usd_micros` | `shadow_micros` | Limit reading |
| --- | --- | --- | --- | --- | --- |
| hop | `D#h1` | 86,500 | 204,000 | 0 | — |
| hop | `D#h2` | 47,000 | 199,500 | 0 | — |
| dispatch | `D` | 133,500 | 403,500 | 0 | — |
| step | `R/2.1/execute/1.main` | 133,500 | 403,500 | 0 | — |
| stage | `R/2.1/execute` | 133,500 | 403,500 | 0 | `tokens` 133,500 of 400,000 = 33 %, `under` |
| stage | `R/2.1/test` (claude on `databricks·ws-1`) | 60,000 | 90,000 | 0 | — |
| stage | `R/2.1/review` (gemini and copilot own logins, `subscription`) | 80,000 | 0 (`included`) | 150,000 | — |
| order | `R/2.1` | 273,500 | 493,500 | 150,000 | — |
| run | `R` | 273,500 | 493,500 | 150,000 | — |
| day | `2026-12-04` (earlier rows: 1,200,000) | — | 1,693,500 | — | `spend` 1,693,500 of 5,000,000 = 33.9 %, `under` |

By profile for order `2.1`: `databricks·ws-1` credits 294,000 (c1 + c2 + the test stage); `databricks·ws-2` credits
199,500; the two subscription logins 0 with shadow 150,000. The review stage's rows are `source: stream`, `grain: hop`,
because those CLIs never pass the proxy.

Had the stage limit been `max: 100000`, row 9 would give `LimitState{used 133500, state reached}` on the stage
roll-up and, with `action: report`, nothing else. With holds counted (D6 option c), the day reading while `c1` is in
flight would be 1,200,000 + 288,750.

### 3.3 Transcript and stream normalisation, per vendor

Each normaliser returns `[]UsageRow` and never prices; `price.Table` does. A `transcript` row gets its `dispatch`
when the vendor session id equals a dispatch record's `session_id`; otherwise it belongs to the session alone.

| Agent | Source file or stream | Fields read | Mapping to `Usage` | `RowID` key | Cost |
| --- | --- | --- | --- | --- | --- |
| claude (store) | `<claude dir>/projects/<slug>/<session>.jsonl`, `…/<session>/subagents/**/agent-*.jsonl`, `…/workflows/<runId>/agent-*.jsonl` | lines with `message.usage`: `message.id`, `message.model`, `timestamp`, `isSidechain`, `usage.{input_tokens, cache_creation_input_tokens, cache_read_input_tokens, output_tokens}` (`transcript/usage.go:60-72`) | one-to-one; one row per `message.id` (last line wins); `<synthetic>` models skipped | `transcript:claude/<message.id>` | none in the file |
| claude (stream) | `--output-format stream-json` result event | `usage.*` as above, `total_cost_usd`, `num_turns` (`claude.go:690-700`); a live session subtracts the previous total (`:826-828`) | one-to-one; `calls` = `num_turns` | `stream:<HopRef>` | `reported` |
| claude (proxy) | upstream SSE or JSON | `usage` objects, per-field max; `cache_creation.ephemeral_1h_input_tokens` (`usage.go:180-208`) | adds `cache_creation_1h_tokens` | `proxy:<CallID>` | price row |
| codex (store) | `$CODEX_HOME/sessions/**/*.jsonl` | `turn_context.payload.model`; `event_msg` `token_count` → `info.total_token_usage.{total_tokens, input_tokens, cached_input_tokens, output_tokens, cache_write_input_tokens}`, cumulative (`agents.go:168-222`) | delta from the previous line; `input` = input − cached − cache write; remainder of `total_tokens` added to input | `transcript:codex/<file stem>#<line>` | none |
| codex (stream) | `exec --json` | `turn.completed.usage.{input_tokens, cached_input_tokens, output_tokens}` (`codex/stream.go:183-188`) | `input` = input − cached | `stream:<HopRef>` | none |
| copilot (store) | `$COPILOT_HOME/session-store.db`, table `assistant_usage_events` | `session_id`, `model`, `created_at`, `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens`, `total_nano_aiu` (`agents.go:639-660`) | one-to-one; `credits_nano` = `total_nano_aiu` | `transcript:copilot/<session_id>/<rowid>` | `reported` (credits); NULL on a BYOK row → price row |
| copilot (stream) | SDK events | `AssistantUsageData.{InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens}`; input includes both cache counts (`sdk.go:547-553`); `SessionLimitsExhausted.{UsedAiCredits, MaxAiCredits}` | `input` = input − read − write; the limit event becomes a `LimitHit{kind cost, unit credits_nano}` | `stream:<HopRef>` | credits from the limit event only |
| gemini / agy (stream) | agy result event | `usage.{input_tokens, output_tokens, thinking_tokens, cache_read_tokens, cost_usd}` (`gemini.go:641,660-662,909-913`) | `output` = output + thinking; `reasoning` = thinking | `stream:<HopRef>` | `reported` if agy ever prints it (the field is read; agy does not send it today) |
| gemini (store) | none read today | — | — | — | — |
| gemini (proxy) | `usageMetadata` | `promptTokenCount` (includes cached), `toolUsePromptTokenCount`, `candidatesTokenCount`, `thoughtsTokenCount`, `cachedContentTokenCount`, per-field max (`usage.go:148-168`) | `input` = prompt + tool prompt − cached; `output` = candidates + thoughts; `reasoning` = thoughts | `proxy:<CallID>` | price row |
| opencode (store) | `opencode.db` (`paths.OpencodeDBPath`, `OPENCODE_DB`), table `message`, JSON `data` | `role = assistant`, `providerID`, `modelID`, `time.created` (ms), `tokens.{total, input, output, reasoning, cache.read, cache.write}`, `cost` (`agents.go:567-591`) | `output` = output + reasoning; `reasoning` kept | `transcript:opencode/<message id>` | `reported` |
| opencode (stream) | `step_finish` part | `cost`, `tokens.{input, output, reasoning, cache.read, cache.write}`, `reason` (`opencode/stream.go:36-39,191-199`) | same; `calls` = steps | `stream:<HopRef>` | `reported` |
| pi (stream) | RPC `message_end` | `usage.{input, output, cacheRead, cacheWrite, cacheWrite1h, reasoning, cost.total}`; output already includes reasoning (`pi/stream.go:98-102`) | one-to-one | `stream:<HopRef>` (superseded by `proxy` rows: pi always runs through the proxy) | `reported` |
| OpenAI chat (proxy) | last `usage` object | `prompt_tokens`, `completion_tokens`, `prompt_tokens_details.{cached_tokens, cache_write_tokens}` (`usage.go:99-134`) | `input` = prompt − cached − write | `proxy:<CallID>` | price row |

Vendor sqlite stores are read with the `sqlite3` binary today (`sqliteJSON`, `agents.go:418`); the fresh tree reads
them through `platform/sqlite` opened read-only.

## 4. State machines

**`HoldStatus`**

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `held` | proxy | before the request is sent |
| `held` | `settled` | proxy | a `UsageRow` was written for the call (`settled`, `partial` or `estimated`) |
| `held` | `released` | proxy | the call ended with no usage to record (refused upstream before any token, client gone before send) |
| `held` | `expired` | any reader | `expires` passed or the holding pid is gone; the estimate stops counting |

**`RowStatus`** is set once at write: `settled`, `partial` or `estimated`. A row is never rewritten; a correction is
a new row whose `id` supersedes by the import cursor (transcript re-import replaces by primary key in the index only).

**`LimitLevel`** (derived, never stored as a transition): `under` → `warn` at 80 % of `max` → `reached` at 100 %.
`reached` → `under` when the scope rolls over (a new day or session) or the owner raises `max`. What `reached` does
is the limit's `action`.

**A dispatch ended by a limit** (ORCH's `DispatchStatus`, unchanged edges): `running` → `failed` with
`budget = limit.kind` and `limit` set, written by the dispatch when the enforcer is `harness`, `vendor` or
`upstream`; an `action: refuse_new` hit on admission writes a record with `not_started` on its hop and the same
`limit`. A budget end is never re-sent (R34, `IsBudget`).

**Context** (per session or dispatch, derived from `Context.Pct()` and events): `ok` → `high` (≥ 80 %) →
`overflow` (the upstream refused the prompt) → `repicked` (one re-pick to a larger window, `settleRepick`) →
`ok`, or → ended with `budget: context` on a second overflow; `high` → `ok` after a compaction.

**`price.Row`**: `current` (today within `effective_from`…`effective_to`) → `superseded` (a later row for the same
key starts; the writer sets `effective_to` of the old row to the day before). Rows are never deleted: a past
`UsageRow.price` must keep resolving.

**Index follower**: per source file, `import_cursor.offset` advances only past complete lines; a file that shrank
restarts at 0 (today's `Follower.Next` rule, `store.go:129-131`).

## 5. Human-authored documents

### 5.1 Price overlay — `prices.yaml` (a view over the vault's `options.prices`)

```yaml
schema: 1
currency: USD            # the only value; present so a reader never guesses
unit: usd_per_mtok       # default unit for rows below
rows:
  - provider: databricks
    profile: ws-1                    # optional; omit for every profile of the provider
    model: claude-sonnet-4-5
    effective_from: 2026-11-01
    rates: {input: 3.00, output: 15.00, cache_read: 0.30, cache_write: 3.75, cache_write_1h: 6.00}
    note: "workspace rate card, read 2026-11-01"   # where the number came from
  - provider: github
    model: gpt-main
    unit: credits_per_call
    per_call: 1.0
    effective_from: 2026-10-01
```

Why YAML and not Markdown with frontmatter: the document is a table of numbers with one comment per row and no
prose body; a Markdown body would be empty. Why not JSON: the owner edits it by hand and needs comments for the
source of each rate. Why a view and not a tracked file: profile names are private and the repository is public, so
the bytes live in the vault; `configure prices --edit` writes the YAML to a private temp file, opens it, validates
(`Price.valid` rules: finite, 0 to 1,000,000, no duplicate model key per provider and date) and stores the result.
Keys map one-to-one to `price.Row`.

### 5.2 Limits on a workflow step or an order

Inside the typed stage block of a workflow `SKILL.md` (parent plan, close-out) or an `*.order.yaml` (ORCH §5.2):

```yaml
- key: execute
  kind: agent
  limits:
    - {kind: tokens, unit: tokens, max: 400000, measure: total, action: report}
    - {kind: cost,   unit: usd_micros, max: 2000000, action: report}
```

`scope` is implied by where the list sits (`stage` under a step, `order` at the order's top level, `run` in the
frontmatter). Why here: the limit is read by the person who reads the step, and it travels with the workflow.
`action` accepts `report` only unless D5 is answered otherwise. These are not overlay keys (R36 is untouched).

### 5.3 Account limits

`routing.spendCap.sessionUSD` and `dayUSD` stay where they are (vault, `configure routing`), decimal USD as today;
they are read as two `Limit` rows. No new file: two numbers do not need a document.

### 5.4 What is not authored

`prices.json` (fetched), the ledger, holds, the index, context files and quota readings are machine state.

## 6. Old → new mapping

| Old | Where | New |
| --- | --- | --- |
| `wire.Usage` | `envelope.go:535` | `meter.Usage` (same four JSON keys; `cost_usd` → `spend`) |
| `Usage.Total()` / `Spent()` | `:545,550` | `Total()` / `Fresh()` |
| `Usage.CostUSD` | `:541` | `Spend.usd_micros` or `shadow_micros` with `basis: reported` |
| `tokenledger.Entry` | `store.go:21` | `ledger.UsageRow` |
| `Entry.Ts`, `CostUSD` | | `at`, `usage.spend.usd_micros` + `price` |
| `Entry.Requested`, `AskedModel`, `Route` | | `asked{model, profile}` |
| `Entry.Call` / `callKind` | `usage.go:292` | `call_kind CallKind` (same values) |
| `Entry.Dispatch`, `Session` | | `trace` (`Trace`), `hop`, `session` |
| `ledgerUsage` + four scrapers | `usage.go:35-208` | `usageimport/wire` returning `meter.Usage` |
| `ledgerCost`, `listPrices` cache, `OwnerPrice`, `ListPrice`, `costRow.priced` | `usage.go:249-289`, `cost.go:57-65` | `price.Table.Lookup` + `Cost` (one function, stamped once) |
| `providers.Price`, `Options.Prices` | `cost_options.go:26` | `price.Row{source: owner}` |
| `router.Price{in, cached_in, out}`, `blended` | `table.go:123`, `pick.go:635` | the same `price.Row` through `Lookup`; `Rates.Blended()` so the pick and the ledger read one row |
| `table.json` `billing` map | `I/assets/router/table.json` | default `billing` per login in the registry (D3) |
| `catalog.ModelPrice`, `TierPrice`, `Prices` | `prices.go:56-82` | `price.Row{source: list}`; `context`, `max_output`, `status` stay with the model catalog |
| `router.Bill*`, `DefaultBilling`, `usage.billing.Mode`, `metered()` | `state.go:40`, `pinned.go:82`, `usage.go:30`, `usage.go:211` | `Billing` on the registry profile (D3) |
| `retry.Budget` | `retry/budget.go:10` | `meter.Budget` (ORCH's enum) |
| `Record.Cutoff` `deadline`, `stall`, `idle` | `agent/budget.go:138` | `budget` (ORCH already maps these) |
| `Record.BudgetKind`, `StoppedAt`, `Changed` | `record.go:125-127` | `budget`, `limit *LimitHit`; `stopped_at`, `changed` unchanged (ORCH) |
| `Record.MaxDepth`, `MaxChildren`, `MaxTreeTokens`; `StoredOverlay` caps | `record.go:116-118` | `caps Caps` (ORCH), read as `[]Limit` |
| `Record.Usage` (last attempt only) | `record.go:120` | `usage` = every try; `hops[].usage` |
| `Record.Account` (`billing_key`) | `record.go:82` | `route.Resolved` login (ORCH folds it) + `UsageRow.billing` |
| `Activity.Usage` | `run.go:1105` | unchanged field, type `meter.Usage` |
| `ErrTreeBudget` text, `dispatch width … reached` text, depth `UsageError` text | `record_read.go:73,88`, `record.go:1129` | `LimitHit{kind tokens\|children\|depth, scope tree\|dispatch}` |
| `contract.Limits`, `Spent`, `Use`, `SpentOf` | `contract.go:211,238`, `budget.go:33-50` | unchanged shapes (ORCH); `SpentOf` reads `ledger` roll-up of the tree instead of scanning every dispatch record |
| `contract.Reason limit` | `contract.go:91` | kept; the contract's fail carries `limit *LimitHit` |
| `wire.budgetRecord`, `DispatchUses`, `SpentBy` | `wire/budget.go` | `ledger.Tree(root DispatchID) Rollup` |
| `providers.SpendCap` | `routing.go:132` | two `Limit` rows (`spend`, `session` and `day`) |
| `spendCapHit` text, `RefusalSpendCap` | `handlers.go:513`, `sessiontoken.go:30` | 402 body carries a `LimitHit`; the dispatch records `budget: spend` instead of `error.kind: quota` (D8) |
| `SessionTotals`, `SpendTotals`, `sessionLedger` | `store.go:172-274` | `ledger.Tail` (same in-process fold) returning `Rollup` |
| `Follower` | `store.go:108` | `ledger.Follower` (unchanged behaviour) |
| `LatencyStats` | `latency.go` | moves with the row's `first_ms`, `total_ms` to the routing area's reader |
| `transcript.ModelUsage`, `Response`, `FileSummary`, `UsageAggregate` | `transcript/usage.go` | `usageimport/claude` → `[]UsageRow`; aggregates are index queries |
| `transcript.Usage`, `LastUsage`, `Window`, `RecordWindow`, `RecordedWindow` | `:246-383` | `meter.Context` + `sessions/<sid>/context.json` |
| `summaryCacheFile` (`transcript-summary`) | `summary_cache.go` | `import_cursor` in the index; the cache file is dropped |
| `usage.agentUsage`, `agentModel`, `tokenMix`, `dailyBucket`, `ledgerAgg`, `swapAgg`, `costRow` | `dev/usage` | query results over `best_row` (`Rollup` with `by`) |
| `codexUsage`, `opencodeUsage`, `copilotUsage` | `agents.go` | `usageimport/{codex,opencode,copilot}` |
| `usage.Budget`, `databricks.BudgetSpend` | `cost.go:153`, `api.go:191` | `LimitState{limit{kind spend, scope login, action report}}` |
| `usage.quota` | `provider_quotas.go:35` | routing catalog's `QuotaReading` |
| status line `lastUsage`, `ledgerTotals`, stamp files | `statusline.go:440-456`, `cache.go:72-90` | `meter.Context`, `ledger.Tail` |
| `spendCapStatus` | `doctor/proxy.go:193` | doctor row over `LimitState` |
| `state/harness/context/<sid>` | bare integer | `sessions/<sid>/context.json` |

## 7. Target package layout (fresh tree)

| Package | Holds | May import |
| --- | --- | --- |
| `meter` | `Usage`, `Spend`, `CostBasis`, `Unit`, `Budget`, `Scope`, `Limit`, `Action`, `Enforcer`, `LimitSource`, `Measure`, `LimitHit`, `LimitState`, `LimitLevel`, `Context`, `Rollup`, `Slice`, `CallID`, `Day` | stdlib only |
| `price` | `Row`, `Rates`, `Tier`, `PriceSource`, `PriceUnit`, `PriceRef`, `Table`, `Lookup`, `Cost`; the YAML codec for §5.1; the list-snapshot reader | `meter`, the id packages (`route`, `models`, `agentid`), `schemas` |
| `ledger` | `UsageRow`, `Grain`, `Source`, `RowStatus`, `CallKind`, `Asked`, `Hold`, `HoldStatus`, `HoldOutcome`; `Append`, `Tail`, `Follower`; the sqlite index (DDL, follower, queries, `Tree`) | `meter`, `price` (types only), `orch` (`Trace`, ids), id packages, `schemas`, `paths`, `sqlite` |
| `budget` | reading limits from their four homes into `[]Limit`; `Evaluate(Rollup, []Limit) []LimitState`; hold bookkeeping for the proxy | `meter`, `ledger`, `price`, the registry reader, `agentconfig` (overlay caps) |
| `usageimport/wire` | the four upstream-reply scrapers | `meter` |
| `usageimport/{claude,codex,copilot,opencode,gemini,pi}` | one normaliser per agent: store reader and stream mapper returning `[]ledger.UsageRow` | `meter`, `ledger`, `sqlite` (read-only), `paths` |
| `usage` (verb) | `claude-code usage`: sync, reports, JSON document | all of the above, the quota reader |
| consumers | `orch` embeds `meter.Usage`, `meter.Budget`, `meter.LimitHit`; the proxy calls `ledger.Append` and `budget`; the status line and doctor call `ledger.Tail` and `budget.Evaluate` | — |

Import rule: `meter` imports nothing of ours; `orch` imports `meter` (never the reverse); no package below `usage`
imports a driver; drivers import `usageimport/<agent>` for their stream mapping, so the mapping exists once.

## 8. Open decisions

- [ ] D1 — Money representation
  a) `int64` micro-USD everywhere stored (sums are exact; `tokens × USD-per-Mtok` is already micro-USD).
  b) keep `float64` USD (no migration; today's `cost_usd`).
  Today: b. Facts: 268,243 rows are summed per report; `addKnown` and NaN-for-unknown exist to work around float
  sums (`cost.go:223-232`). Recommended: a; `cost_usd` is read from v1 lines and multiplied once · Blocks: `Spend`.

- [ ] D2 — Ledger store
  a) JSONL stays the record, sqlite index beside it (two files; index rebuildable; proxy path unchanged).
  b) sqlite only (one file; the proxy's write can meet a busy database).
  c) JSONL only (no new file; every query decodes all rows).
  Today: c, 75.5 MB, 268,243 rows. Recommended: a · Blocks: §1.12, the `usage` verb.

- [ ] D3 — Where `Billing` comes from
  a) an explicit `billing` key on each registry profile, defaulted by auth (`cli` → `subscription`, `none` on a
  local row → `free`, everything else → `credits`).
  b) keep `DefaultBilling` (key auth → `credits`, else `subscription`).
  Today: b, which labels Databricks oauth, m2m and pat rows `subscription` while the proxy prices every one of their
  calls; `tierpool.go:364` special-cases Databricks for that reason. Recommended: a · Blocks: cost rule step 1.

- [ ] D4 — Cost of subscription usage
  a) `usd_micros = 0` and the equivalent in `shadow_micros` (reports show "$0 charged, $X at list").
  b) record the vendor's figure as cost (Claude Code prints `total_cost_usd` on a plan login too).
  c) record nothing.
  Today: mixed — the dispatch record keeps Claude's figure as `cost_usd`; the ledger has no row at all for these
  routes. Recommended: a · Blocks: `Spend`, the worked example's review stage.

- [ ] D5 — Limits above the dispatch (stage, order, run)
  a) `action: report` only: the roll-up shows `reached`; nothing stops.
  b) also allow `refuse_new` (the runner does not start the next step) and `stop`.
  Today: no such limit exists. Option b adds a stop that does not exist (R40). Recommended: a · Blocks: §5.2.

- [x] D6 — Holds
  a) no holds (today): the cap compares settled rows; concurrent calls can pass it by their combined cost.
  b) record holds and show them (doctor, `LimitState.held`); the cap comparison is unchanged.
  c) count open holds in the existing `spendCap` comparison (the cap fires earlier by the held estimate).
  Facts: the estimate is bytes/4 plus `max_tokens`; in the worked example it is 1.5 to 11 times the settled cost.
  Option c moves an existing threshold (R40). Recommended: b · Blocks: `Hold`. Answer: (a) — owner (2026-12-04): no holds gating / do not do any R40 gate.

- [ ] D7 — `Budget` values
  a) add `turns`, `spend`, `children`, `depth`, `leaves`; stop writing `contract` (scope carries it).
  b) add only `spend` and `turns`; keep width and depth refusals untyped and `contract` as is.
  Today: 7 values, 3 stops with no value. Recommended: a (labels only) · Blocks: ORCH §1.10's `Budget` row.

- [ ] D8 — A spend-cap refusal read as account quota
  a) the proxy's 402 carries a `LimitHit`; the dispatch records `budget: spend` and the account is not marked.
  b) leave it (`KindForStatus(402)` → `quota`).
  Facts: `retry.go:245`; no reader of `RefusalSpendCap` under `I/agent` or `I/driver`; the effect on the router's
  account state was not traced. Option a removes a possible hold, adds none. Recommended: a after tracing.

- [ ] D9 — Day boundary
  a) the machine's local day (today: `dayKey`, "per local day" in the cap's text).
  b) UTC.
  Stored `at` is UTC either way. Recommended: a, with the zone written in the index's `meta` so a moved machine is
  visible · Blocks: `Day`, the day cap.

- [ ] D10 — `Dispatch.usage` counts every try
  a) all hops and retries (matches what was charged).
  b) the last attempt only (today).
  Fact: the tree-token cap sums `Record.Usage` (`record_read.go:168`), so a) raises what that existing cap sees for
  retried dispatches — the cap would refuse a child sooner (R40). Recommended: a for the record, with the tree cap
  kept on last-attempt totals (`Hop.usage` of the answering hop) until the owner says otherwise.

- [ ] D11 — Importing unproxied usage
  a) on demand: `usage sync`, run by the `usage` verb and doctor.
  b) at session end, from a hook.
  Fact: the scan has a 10 s budget today (`agents.go:115`). Recommended: a (no hook time added).

- [ ] D12 — Cost stamped once or re-priced
  a) stamp at settle with `price`; a report re-prices only with `--reprice`.
  b) always re-price at report time (today's `usage --cost`).
  Fact: both happen today and can disagree for the same rows. Recommended: a.

- [ ] D13 — Tiered list prices
  a) apply `tiers` per call (needs the call's prompt size: available on `call` rows only).
  b) base tier (today).
  Recommended: a for `grain: call`, b otherwise, with `basis: list` either way.

- [ ] D14 — `Context.used` includes the last output
  a) yes (today's `LastUsage` sums all four counts).
  b) prompt only.
  Recommended: a (the output is in the next prompt).

- [ ] D15 — Ledger retention
  a) keep everything (today: `Keep: "usage history is the ledger of record"`).
  b) rotate `ledger.jsonl` yearly into `ledger-<yyyy>.jsonl`; the index keeps every row.
  Recommended: b once the index exists.

- [ ] D16 — How a proxy row learns its hop (from the Opus draft, D-U12)
  a) the launcher puts the hop in the base URL (`/d/<id>/h<n>/…`); whether each CLI keeps that path is unverified.
  b) a request header set by the launcher's child environment.
  c) the index infers it: a row belongs to the hop whose start and end times in the dispatch record contain `at`.
  Today: the proxy knows the dispatch id only (`netguard.go:242`). Recommended: c first (no launch change), a when
  verified per CLI · Blocks: `UsageRow.hop` on `proxy` rows, `Hop.usage`.

- [ ] D17 — List prices for providers other than Databricks (from the Opus draft, D-U8)
  a) price every provider's list row in reports; the spend cap keeps summing what it sums today.
  b) keep `ListPrice` Databricks-only (`prices.go:163`).
  Fact: with b, an API-key OpenAI or Google row is `basis: unknown`. Letting the cap sum newly priced rows would make
  an existing cap fire sooner (R40), so that part stays out. Recommended: a.

- [ ] D18 — Ledger rows for `cli` passthrough calls the proxy already sees (from the Opus draft, D-U4)
  a) write them with `billing: subscription`, `usd_micros 0`, `shadow_micros` at list.
  b) keep skipping them (`metered`, `usage.go:211`).
  Facts: a adds no money to the cap's sum; it raises the status line's session token figure, which sums every row
  of the session (`store.go:261-265`). Recommended: a, with the status line total unchanged in meaning ("tokens
  this session moved through the proxy").

- [ ] D19 — An audit action for a spend-cap stop (from the Opus draft, D-U14)
  a) add `audit.Action` `spend_cap_hit` (a log line; nothing is refused by it).
  b) leave it in the proxy log only (`handlers.go:520` logs the unreadable-ledger case; the 402 itself is not logged
  there).
  Recommended: a.

## Differences from the Opus draft

The draft is `memory/reports/2026-12-04-research-20261204T083714.396-claude.md` (background job
`20261204T083714.396-claude`, finished `done`, 589 lines). Its claims were checked against the code at `6b3960350`.

**Folded in from the draft (each verified).**

| What | Evidence checked | Where it landed |
| --- | --- | --- |
| A third price shape, `router.Price{in, cached_in, out}` and `blended` | `table.go:123-128`, `pick.go:635` | Target shape, 0.1, §6 |
| Ledger timestamps carry the local offset | `usage.go:224-228`; newest live line ends `-05:00` | Target shape; v2 `at` is UTC |
| The proxy knows only the dispatch id, not the hop | `netguard.go:242`, `usage.go:226` | `UsageRow.dispatch`, index-only `trace`, D16 |
| `logLedgerUsage` has seven call sites | `git grep 'logLedgerUsage('` | 0.1, §1.8 wording |
| `piguard` is the reader of `BudgetNotice` | `I/hooks/pi/piguard.go:105-111` | 0.1 |
| The contract sum and the tree cap treat a running record differently | `wire/budget.go:50-60`, `record_read.go:164-168` | 0.1 |
| The billing table in `table.json`; `APIKeyAuth` = a header style | `I/assets/router/table.json:4-12`, `providers.go:120-123` | 0.1, §6, D3 |
| Join a vendor transcript row to a dispatch by `session_id` | `Record.SessionID` (`record.go:69`) | §3.3 |
| Decisions on the hop, wider list prices, `cli` passthrough rows, an audit action | above | D16–D19 |

**Disagreements.**

| Topic | Opus draft | This catalog | Reasoning |
| --- | --- | --- | --- |
| Money type | `Cost{amount float64, unit}`; a sum of mixed units is marked `none` | `Spend{usd_micros, shadow_micros, credits_nano int64}` | one order can hold Databricks USD and Copilot credits (the worked example's review stage); two integer fields add without losing either, and `tokens × USD-per-Mtok` is already micro-USD |
| Where a reservation lives | `reserve`, `settle`, `release` lines in `ledger.jsonl` | `Hold` lines in `state/usage/holds/<proxy pid>.jsonl`; the ledger keeps one line per call | the ledger has 268,243 lines today; two or three lines per call doubles what every tail fold and v1 reader scans (`SessionTotals`, `Follower`), and a still-running v1 proxy would decode a `reserve` line as a zero-count entry. A per-pid file needs no lock and expires with its process |
| Normalised vendor record | a separate `Sample` type beside `LedgerRow` | one `UsageRow` with `source` and `grain` | the owner asked for one record; the double-count rule is then one view (`best_row`) instead of a rule joining two types |
| `Budget` values | split `cost` into `usd`, `credits`, `turns`; add `spend_cap` | keep `cost`, add `turns`, `spend`, `children`, `depth`, `leaves` | the unit is on `LimitHit.unit`, so `usd` and `credits` as enum values would say it twice; old records with `cost` stay valid. The draft leaves width and depth refusals without a value; they are stops a reader meets |
| How a 402 surfaces | "unverified" | `KindForStatus(402)` = `KindQuota` (`retry.go:245`), and no reader of `RefusalSpendCap` under `I/agent` or `I/driver` | checked; the router's reaction is still untraced (D8) |
| `Limit.max` type | `float64` | `int64` in the limit's unit | every unit here is integral (tokens, micro-USD, nano-credits, seconds, counts) |
| What reaching a limit does | folded into `Enforcer` (`notice`, `report`, `admission` are enforcer values) | `Action` (`report`, `notice`, `refuse_new`, `stop`) apart from `Enforcer` (`harness`, `proxy`, `vendor`, `upstream`) | "who checks" and "what happens" vary independently: the harness both notices (contract) and refuses (tree) |
| Timing limits | not listed as `Limit` rows | `deadline`, `stall`, `idle`, `output`, `context` rows included | the task asks to reconcile all seven `retry.Budget` kinds; five of them are these |
| Context window | keep the bare integer file; `transcript.Usage` becomes a `Rollup` | `meter.Context{window, used, peak, source, compactions}` in `sessions/<sid>/context.json` | context is the size of the last prompt, not a sum, so a roll-up type misstates it; an unversioned file breaks the stated convention |
| Usage above the dispatch | a `usage` field per node in ORCH's `run-status` fold | computed from the index; `status.json` may cache it | `status.json` is already a rebuildable fold, so both agree on the carrier; the difference is that no writer is required to keep it |
| Price effective dates | none (`PriceBook`, `options.prices` unchanged) | `effective_from`, `effective_to`, `PriceRef` with the date | the brief asks for them; without a date a stamped cost cannot be re-derived after a rate change |
| Owner price document | "never hand-edited"; JSON in the registry only | the same vault value, edited as a YAML view (`configure prices --edit`) | the store is the same; the draft has no place for the source and date of a rate, which is what the owner asked a document format for |
| Input estimate | body bytes / 3 | body bytes / 4 | `transcript.EstimateTokens` already uses 4 (`context.go:43`); one rule, and D6 measures its error before anything could depend on it |
| Package home | `I/platform/usage` plus `I/dev/usage/vendor` | `meter`, `price`, `ledger`, `budget`, `usageimport/<agent>` | `usage` is already the verb package (`I/dev/usage`); a leaf `meter` lets `orch` embed `Usage` and `Budget` with no cycle, and drivers import their own normaliser instead of a `dev` package |
| "pi refuses a vendor budget" (draft 0.3, `route.go:116`) | a refusal | not listed as a limit | line 116 is an entry in the list of options a pi run would lose; `rules/agent.md` says a vendor budget keeps the agent's own CLI. No refusal was found there |
| Date line | 2026-12-05 | 2026-12-04 | the job id and the newest ledger line are both 2026-12-04 |

**Where the draft was right and the access catalog is not.** Both this catalog and the draft find that
`I/proxy/reserve.go` reserves proxy slots; ACCESS lines 36 and 61 should be corrected in the merged catalog.

## Phases

Design only; this plan has no runnable surface and no commit. The wave gate, when tasks exist:

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/<changed pkg>/...
```

### Phase 0 — Baseline (no commit)

Capture `claude-code usage --format json --cost --days 7`, `claude-code doctor` (the spend row) and
`rtk wc -l state/usage/ledger.jsonl` before any port; later phases diff totals per profile and model against it.

## Tasks

None before approval stop 1. Port order, once the merged catalog exists: `meter` (adds only) → `price` → `ledger`
(v2 reader and index) → `usageimport/*` (one leaf per agent, disjoint) → `budget` → repoint proxy, dispatch record,
status line, doctor, `usage`.

## Risks

- **Double counting across sources.** Catcher: the `best_row` view; control: a proxied codex dispatch must show
  the same total with and without its `stream` row present.
- **v1 ledger lines without `profile`.** `ProfileName()` falls back to `provider` (`store.go:160-165`); the v2
  reader keeps that rule and marks such rows `billing: credits`, `basis: owner` only when `cost_usd > 0`.
- **Estimate quality.** bytes/4 is not a tokenizer; `released_micros` per model (query in §1.12) measures it
  before D6 c could be considered.
- **`Budget` moving packages** changes ORCH §1.10's home, not its values; the merged catalog must list it once.
- **Not traced:** the router's reaction to a 402 (D8); codex `token_count` fields beyond the five read today;
  whether Copilot's `total_nano_aiu` is per call or cumulative per session (the reader sums `IS NULL` only).

## 9. Missing details (audit 2026-12-04)

- **Multi-writer safety on `ledger.jsonl` and `ledger.db`:** multiple scoped proxies (`daemon`, `phase`, `ask`) plus
  `usage sync` write rows concurrently. Lines exceeding POSIX `PIPE_BUF` (4 KiB on Linux / 512 B guaranteed minimum)
  can interleave under raw `O_APPEND`. Either keep every `UsageRow` JSON line strictly below 4 KiB (no prose or bodies)
  behind a per-writer file (`state/usage/ledger/<day>/<pid>.jsonl` folded by the index follower — lock-free, matches
  the `holds/<pid>.jsonl` pattern), or serialize appends to `ledger.jsonl` with an advisory `flock`.
- **SQLite pragmas for `ledger.db`:** open with `PRAGMA journal_mode=WAL`, `PRAGMA synchronous=NORMAL`,
  `PRAGMA busy_timeout=5000`; `statusline` opens read-only (`?mode=ro`) with a 50 ms budget so a slow index catch-up
  never delays prompt rendering (R22).
- **Optional `tries` array on `UsageRow` (cross-reference `schema-proxy-router.md` D4):** to avoid doubling writes
  with a separate `calls/<day>/*.jsonl` log, `UsageRow` adds optional `tries []TrySummary` (`n`, `login`, `mode`,
  `http_status`, `outcome`, `ms`, `error_kind`, `hold_until`) and `losses []loss.Loss` populated on `source: proxy`
  rows. That gives `Hop.served_by` and `Hop.tries_moved` from one ledger without a second per-request log.
