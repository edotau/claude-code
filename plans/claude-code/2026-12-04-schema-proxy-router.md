# Plan: Schema catalog for proxy and router internals (table, pick, translation, tries, quota)

Suggested slug: schema-proxy-router

Date: 2026-12-04. Snapshot: `6b3960350` (line numbers drift; type and function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Intended home: `~/.claude/plans/claude-code/2026-12-04-schema-proxy-router.md`. Written here because plan mode
permits this one file. Design only: no code changes, no tasks until approval stop 1 (sections 1–8).
Paths are relative to `/Users/edotau/.claude/`; `I/` = `internal/`.

## Context

**Goal.** The proxy-and-router part of the schema catalog asked for in the parent plan
(`2026-12-04-inventory-as-found.md`). Owner: "the model
routing needs to be well structured"; "one schema all the way through, no leaking of envs, creds, wrong tool";
"there are not unlimited options"; "every schema and type value ... that I can follow through a DAG"; "reusability".
The target is a fresh tree; each type below says what it replaces.

**Reused by name, not redefined.** From the orchestration catalog (`2026-12-04-schema-orchestration.md`): `Trace`,
`DispatchID`, `HopRef`, `RunID`, `route.Resolved`, `Hop`, `DispatchStatus`, `ErrorKind`, `Budget`, `FailKind`,
`Usage`, `Check`, `Verdict`. From the access catalog (`2026-12-04-schema-access.md`): `AgentID`, `ProviderID`,
`ProfileID`, `LoginID`, `ModelID`, `RouteID`, `Wire`, `Identity`, `Reach`, `Reason`, `Proof`, `ReachError`,
`LoginState`, `IdentityState`, `RouteState`, `Served`, `ServedModel`, `Ready`, `Inventory`, `InventoryRow`, `Miss`,
`Exposure`, `EndpointKind`, `Billing`, `SessionClaims`, `TokenID`, `Loss`, `LossKind`, `Report`. From the memory and
hooks catalog (`2026-12-04-schema-memory-hooks.md`): `worktree.FailureKind` (`proxy_down`, `proxy_5xx`).

**Where the sibling catalogs disagree on a shared word, and the pick.**

| Word | Orchestration | Access | Pick | Reason |
| --- | --- | --- | --- | --- |
| wire | `route.Wire`: `anthropic`, `openai`, `responses`, `gemini`, `serving` | `Wire` in `I/routing/served`: `anthropic`, `openai`, `responses`, `gemini`, `invocations`; `serving` is a `Surface` | access's values, orchestration's home (`route.Wire`) | `serving` is `options.wire` on a row (`rules/providers.md` → Naming), not a dialect any request is encoded in; `route` is the stdlib-only leaf every package may import (`I/routing/route/route.go:1`) |
| runner | `route.Runner`: `cli`, `serve`, `pi`, `sdk`, `http` | `agentid.RunnerID`: `cli`, `pi` | `route.Runner` with five values | the three extra values are code paths that exist (orchestration §8.1); two values would record `serve`, `sdk` and `http` runs as `cli`, as today |
| agent id type | `agentid.Agent` | `AgentID` in `agentid` | `route.AgentID` | one spelling family (`AgentID`, `ProviderID`, `ProfileID`, `LoginID`, `ModelID`, `RouteID`); it must live in `route` because `Resolved` holds it and `agentid` imports `route` today (`I/routing/agentid/agentid.go:10`) |
| provider / profile / model types | `route.Provider`, `route.Profile`, `route.Model` | `ProviderID`, `ProfileID` in `route`; `ModelID` in `I/routing/models` | access's names, all in `route` | `Resolved` cannot import `models`; `models` imports `route` |
| attempt | the n-th dispatch of a step (`Trace.attempt`) | — | keep; the proxy's per-request upstream call is a **`Try`** | the proxy code already says `try` (`I/proxy/server/server.go:628`); `attemptLadder` and `walkAttempts` are renamed |
| hop | one route tried inside a dispatch (`Hop`) | — | keep; a proxy sibling failover is a `Try` inside one `Call`, never a hop | two levels exist today under one word (`passthroughHop`, `PlanHop`, `wire.Hop`) |
| failure class | `Error{kind ErrorKind, message}` | `ReachError{Status, Reason, HTTPStatus, RetryAfter}` | both, linked: `ReachError` gains `Kind ErrorKind`; `Error` is its stored projection | one classifier, two views: `ErrorKind` says what the dispatch does next, `Reach`+`Reason` say what was learned about the login or model |
| in-flight claim | folded into `Claim{kind: file, order, lane}` | — | not folded: it is a `Slot` (§1.8) | a slot counts concurrency on a login; `ClaimKind` has no value for it and a claim is never counted |
| quota-file health fields | — | six fields leave `quota.json` for `LoginState` | accepted, with one change (D3) | holds are per login+model for every agent; `routes[RouteID]` carries an agent |
| phase | a plan grouping label only | — | proxy team host `phase` becomes `run` | the "phase proxy" is hosted by the process that owns a run; its scope id is the `RunID` |

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| The routing table is one typed document | **Wrong** | three sources merged at load: `I/assets/router/table.json` (rows, billing, weights, `databricks` buckets, `opencode_sub`), the registry's `routing` object (`providers.Routing`, `I/routing/providers/routing.go:25-45`), `I/assets/catalog/ranks.json` (tiers, rotation, local, families) |
| `gateway resolve` and a dispatch share one decision record | **Wrong** | four records: `router.PickResult` (`router/pick.go:56`), `agent.Chain` (`agent/route.go:127`), `agent.RoutePlan` "the shadow route plan" (`route.go:132`, `routeplan.go:90`), `agent.ModelRoute` (`modelroute.go:22`); `Resolve` trims candidates for a preview (`route.go:611-612`) |
| A pick records why a candidate was dropped | Half | `Skip{Agent, Gate, Reason}` for six gates (`pick.go:25-34,49-53`); `tierUnusable`, `bucketRunnable`, fence and rank drops leave no record (`router/table.go:111-120`) |
| Fallback has one typed vocabulary | Half | modes `none`, `pin`, `agents`, `all` (`route/settings.go:17-20`) map to `Policy{Kind, Agents, OffArm, Source}` (`router/policy.go:70-95`); `PolicySameWorkspace` is declared and no mode produces it (`policy.go:19`, `PolicyOf` `:86-98`) |
| The proxy translates every dialect pair | **Wrong** | one pair: Anthropic Messages → OpenAI chat and back (`I/proxy/translate/translate.go:1`); "the translate path has no Responses wire" is a 400 (`server.go:647-650`); Responses and Gemini requests are passed through in their own dialect (`passthrough.go:87`) |
| Translation losses are reported | **Wrong** | thinking, `cache_control`, `top_k` and non-search server tools are dropped silently (`translate.go:2`, `request.go:288-290`); a PDF document is a 400 text (`request.go:366-376`) |
| A proxy failover is recorded per request | Half | `audit.Log(audit.RouterFallback, …)` with a status string (`server.go:457-470`), a line in `proxy.log`; no per-try record a dispatch can read |
| Holds honour Retry-After | Holds | `retryAfter` (default and cap, `handlers.go:264-270`), `coolDown` (`:174`), `coolModel` (`quota.go:170`), `markDead` 30 min (`quota.go:128`, `server.go:98`) |
| `quota.json` has a schema key | **Wrong** | "bare map, no schema field", version 0 (`router/state.go:640-651`) |
| Runner is one enum | **Wrong** | `route.Runners` = `auto`, `pi`, `cli` (`route/settings.go:22-24,42`); `RunnerKind` marshals `pi` and `own` (`agent/routeplan.go:23-51`) |
| A sticky sibling pick for cache locality exists | Holds | `WorkspaceQuery.StickyKey` (`router/arm.go:52`) |
| Proxy teams are a typed, registered schema | Holds | `proxyteam.Team`, `Kind`, `Host`, `Lifetime`, `Borrow` (`I/proxy/proxyteam/proxyteam.go:10-92`); formats `proxy-teams`, `proxy-scope`, `router-runtime` registered |
| Concurrency caps already exist | Holds | `inflight.Limits` (`I/routing/inflight/limiter.go:458-486`), `retry.DefaultPerKey` 4 (`I/agent/retry/limit.go:19`), local admission (`router/local.go:186-200`) |

**Approaches.**

- DECISION: one decision record, `RoutePlan`, produced by one pure function from four typed inputs (request,
  `Inventory`, `RoutingTable`, `HealthView`). `gateway resolve` prints it; a dispatch stores it and walks its
  `hops`. Rejected: keep `PickResult` + `Chain` + `RoutePlan` + `ModelRoute` and add a comparer (four records can
  still disagree; the preview trim at `route.go:611` is such a case).
- DECISION: one neutral in-memory message model (`msg`) with one codec per `Wire`; every dialect decodes to it and
  encodes from it, the same shape as `vendorcfg.Codec`. A same-dialect request skips the model and is relayed as
  bytes (today's passthrough). Rejected: a translator per pair (12 for four dialects; one exists).
- DECISION: no new breaker, lock, wait or cap. The holds that exist become `Reach: held` rows with `held_until`
  (access §1.4); the walker reads them. Every new limit idea is in §8 with facts (R40).
- DECISION: the proxy calls upstreams through one small interface with optional capability interfaces by type
  assertion. Rejected: `As[T]` — it is needed only when decorators wrap a provider; here the cross-cutting work
  (auth, holds, usage tee) is done once in the try walker, so nothing wraps.
- Rejected: a sqlite store for this area — every read is by key (login, model, day) or a whole small file (D9).

## 0. Inventory as found

### 0.1 Routing table and registry routing object

| Item | Where | Values / shape |
| --- | --- | --- |
| `providers.Routing` | `I/routing/providers/routing.go:25-45` | `weights`, `cells` (agent → alias → `RouteCell`), `servedAware *bool`, `claudeAnywhere *bool`, `ladders` (name → `[]Rung`), `opencode`, `spendCap`, `classifier []string`, `pool`, `modelRoutes` |
| Pools | `routing.go:48-60` | `claude` (default), `native`, `hybrid`, `databricks`, `auto` |
| `modelRoutes` entry | `routing.go:72-79` | string `provider:profile`; profile `auto` = any profile of the provider |
| Classifier backends | `routing.go:105-115` | `jev`, `fast`, `local`; default order `["jev","fast"]`; keyword rules always last; retired `haiku` tolerated (`:122`) |
| `SpendCap` | `routing.go:133-142` | `sessionUSD`, `dayUSD` (`*float64`, in (0, 1000000]) |
| Ladder names | `routing.go:159-165` | `default`, `databricks` |
| `Rung` | `routing.go:168-175` | `agent`, `provider`, `models []string`; label `agent/provider` with `*` for an unset side |
| `OpencodeRouting` | `routing.go:178-187` | `ladder`, `workRepoMarkers`, `freeTiers`, `freeFirstOutput` (floor 90 s, `:22`) |
| `router.RouteTable`, `fileTable` | `I/routing/router/table.go:137-168` | `billing` (account key → billing), `weights`, `rows` (canonical Claude id → agent → `Cell`), `opencode_sub` (sub id → alias → `Cell`), `databricks` (alias → ordered model list) |
| `Cell`, `Price` | `table.go:124-135` | `model`, `effort`, `account_key`, `price {in, cached_in, out}` USD per 1M tokens |
| Asset | `I/assets/router/table.json` | weights `price 0.4`, `headroom 0.4`, `latency 0.2`; 9 billing entries; 3 rows × 6 agents; 5 opencode subs; 4 Databricks buckets |
| Account key | `table.json`, `router/state.go:325-360` | `<provider>·<profile>` (`anthropic·ultra`); also `opencode·<sub>`, `github·unpinned` (`table.go:198`), `advisor:<source>` (`cooling.go:63`) |
| Billing | `router/state.go:40-44` | `subscription`, `credits`, `free` |
| Scored dimensions | `router/pick.go:113-119` | `price`, `headroom`, `latency` (each 0–1, 1 better) |
| Agent plans | `I/routing/providers/providers.go:177-180,261-265` | `agentPlans` (agent → `[]Plan{id, tier, provider}`), `agentPlanFormat` |
| Ranks | `I/assets/catalog/ranks.json`; `I/routing/catalog/rank.go:18-58` | `tiers` (tier → needed capability: fast 1, standard 4, deep 5, frontier 5); `rotation` per tier (`min`, `max`, `max_cost`, `only`, `skip`, `defer_cost`, `defer_turns`); `local {stage, tiers, lead_every, max_prompt}`, stages `off`, `shadow`, `last` (`rank.go:60`); `families[] {match, capability, speed, cost, rotate}` (64 patterns) |
| Tiers | `I/routing/models/models.go:25` | `fast` → haiku, `standard` → sonnet, `deep` → opus, `frontier` → fable |
| Jev tier question | `I/assets/router/jev-tier.json` | `type: choice`, `instructions`, `criteria {fast, standard, deep}` (no `frontier`) |
| Keyword classifier | `I/routing/router/tier.go:14-60,132` | verdict `neutral`, `low`, `high`; seven regex rules |
| Jev result | `I/routing/jev/jev.go:118-140` | `Result{Pick, Confidence, Ms, Probs}`; error classes off, training, timeout, bad response, down |

### 0.2 Pick, plan, chain

| Item | Where | Values / shape |
| --- | --- | --- |
| Gates | `router/pick.go:25-34`, `state.go:320` | `row`, `available`, `account`, `exhausted`, `free`, `off`, `auth` |
| `Candidate` | `pick.go:37-46` | `agent`, embedded `Cell`, `state`, `billing`, `scores`, `total`, `profile` |
| `Skip`, `PickResult`, `PickOpts`, `PinSpec` | `pick.go:49-103` | skip = `agent`, `gate`, `reason`; result = `alias`, `want`, `weights`, `candidates`, `skipped` |
| Account states | `router/state.go:33-52` | `ok`, `low` (≥ 90 %), `exhausted` (100 %), `unknown`; stale after 15 min |
| `RotatedLead` | `pick.go:190-193` | `row`, `drop []string` |
| Fallback modes | `I/routing/route/settings.go:17-20` | `none`, `pin`, `agents`, `all`; `1/true/yes` = `all` |
| `Policy` | `router/policy.go:15-75` | kind `none`, `same-workspace`, `any-in-fence`; source `default`, `env`, `overlay`, `typed`; `agents`, `off_arm` bools |
| `ProviderMode`, `Role`, `ClaudeProvider`, `RoleCell` | `router/role.go:14-66` | modes `rotate`, `exclusive`; roles `owner` (opus), `fleet` (sonnet, haiku) |
| `pickLadder`, `rungGroup`, `ChainHop` | `router/ladder.go:58-100,492` | ladder state per pick; `ChainHop{Agent, Profile, Account, Model}` |
| `RunnerKind`, `Runner` | `I/agent/routeplan.go:23-56` | `pi`, `own` (JSON) |
| `Workspace`, `Tier`, `ParentRoute`, `RoutePlan`, `PlanHop`, `Retried` | `routeplan.go:59-145` | plan = `agent`, `runners`, `pool`, `tier {Asked, Signal, Alias, Note}`, `fence`, `fenced`, `fallback`, `barred`, `admitted`, `agents`, `local` |
| `agent.Dispatch`, `Chain`, `step`, `RouteReq` | `I/agent/route.go:27-43,127-134,412-416,587-599` | dispatch has 11 private pick flags (`otherRoute`, `swap`, `routerChose`, `rung`, `quotaOverflow`, `runFor`, …) |
| `TierSlot` | `I/agent/tierpool.go:42-55` | `agent`, `source`, `provider`, `profile`, `account`, `alias`, `model`, `effort`, `billing`; key `profile/model` |
| `PoolMember` | `I/agent/rotation.go:676-682` | `model`, `next`, `held`, `held_until`, `last_picked` |
| `LocalHop`, `localRules` | `I/agent/localhop.go:25-35` | `Workspace`, `Barred` |
| `ModelRoute`, `ModelQuery` | `I/agent/modelroute.go:22-84` | `source`: `prefix`, `type`, `flag`, `account`, `pool`, `session`, `pin`, `default`, `own-login`; `served`: `no`, `unverified`; `dialect` also `own-login` |
| `UnacceptedKind` | `I/agent/accept.go:22-29` | `prefixed`, `unserved`, `cold`, `unknown` |
| `route.Route`, `Target`, `Fence` | `I/routing/route/route.go:22-36`, `fence.go:6-9` | `Providers` list `route.go:16`; `AutoArm` = `auto` (`:19`) |
| `providers.Target`, `Selection` | `I/routing/providers/resolve.go:17-41` | `Provider *Provider`, `Model`, `ContextTokens`, `Pinned` |
| Dispatch-level walk | `I/agent/fallback.go:55-80` | `walk` → `step` per `Chain.Dispatches`, then `overflow`, then `runLocal` |
| Local last hop | `router/local.go:41-66,186-200,263-270,309-318` | `LocalDown` (8 reasons), `LocalProbe`, `LocalOutcome` `admitted`, `busy`, `cancelled`, `LocalState`, `localNote` |

### 0.3 Model catalog

| Item | Where | Values / shape |
| --- | --- | --- |
| `entry`, `TokenLimits`, `spelling`, `catalog` | `I/routing/models/catalog.go:13-46` | `id`, `version`, `thinking`, `responses_only`, `chat_only`, `family`, `wire` (rule → exact id), `limits {context, output}`, `efforts` (agent → efforts) |
| Asset | `I/assets/models/catalog.json` | `model_alias`: `opus`, `sonnet`, `haiku`, `fable`, `astra`; `spellings`: `anthropic`, `databricks-serving` (prefix `databricks-`), `dotted`, `agy` |
| Aliases | `models/models.go:14-25` | `AliasNames` = opus, sonnet, haiku, fable (`astra` is in the asset, not in this list) |
| `Family` | `models.go:214-221` | `claude`, `gpt`, `gemini`, `other`; `FamilyName` = catalog family, else first token (`:401`) |
| `Type` | `models.go:365-376` | `claude`, `codex`, `copilot`, `gemini`, `coworker` (retired) |
| 1M marker | `models.go:48`, `resolve.go:25-31` | `[1m]` suffix, kept only for opus/sonnet 4.x |
| `Effort` | `I/routing/agentid/agentid.go:78-88` | `minimal`, `low`, `medium`, `high`, `xhigh`, `max` |
| `RouteFacts` | `agentid.go:103-121` | `EffortSuffix`, `AnthropicRoute`, `FreezeTarget`, `ModelFamily`, `ResponsesRoute`, `SubLadder`, `Discovery`, `DefaultDatabricksRunner`, `NoOwnLogin`, `nativeEfforts` |
| `ModelSetting` | `models.go:418-428` | Claude Code `effortLevel`, `maxEffortLevel`, `autoCompactWindow` per alias |
| `catalog.ModelEntry`, `Key`, `State`, `Source` | `I/routing/catalog/inventory.go:21-95` | state `ready`, `not_ready`, `unlisted`, `unknown`; source `served-cache`, `snapshot`, `live`, `own-login`, `static` |
| `Rank`, `Ranked`, `Choice`, `Candidate` | `catalog/rank.go:18-145` | tools verdict `yes`, `no`, `""` |
| `Fit`, `FitCell`, `Outcome` | `catalog/fit.go:44-72` | Beta counts per (alias, agent, rank pattern) |
| `Prices`, `ModelPrice`, `TierPrice` | `catalog/prices.go:56-90` | usage area owns the meaning; listed for the carrier table |
| `OpencodeModel`, picker additions | `providers/opencode_menu.go:120`, `catalog/picker.go:480` | menu in the vault; sealed `picker-additions/v1` records |

### 0.4 Proxy and translation

| Item | Where | Values / shape |
| --- | --- | --- |
| `Router` | `I/proxy/server/server.go:42-92` | in-memory maps `cool`, `dead`, `deadAt`, `cred`, `effortNone`, `gateway`, `advisorHold`, `files` |
| `attemptLadder`, `fallbackError`, `prevStatus` | `server.go:259-333` | ladder = `rows []providers.Target`, `primary`, `coolingFrom`, `ranked`, `spendCap`; error = `status`, `hard`, `auth`, `text` |
| Retryable statuses | `handlers.go:33` | 429, 500, 502, 503, 504, 529 |
| `passthroughHop`, `passthroughTPM` | `passthrough.go:319-326,431-439` | one sibling hop on a per-minute-token 429 |
| Call kinds | `server/usage.go:292-302`, `server/advisor.go:29` | `messages`, `messages_tiny`, `count_tokens`, `responses`, `chat`, `gemini`, `other`, `advisor` |
| Paths | `daemon.go:66`, `dispatchtag.go:11`, `sessions.go:241-244`, `lease.go:10-11`, `retry.go:17` | `/p/<profile>/…`, `/d/<tag>/…`, `/v1/messages[/count_tokens]`, `/healthz`, `/internal/session`, `/internal/drain-if-idle`, `/internal/opencode/{lease,release,retry}` |
| `State`, `HolderState`, `Status`, `RestartRow`, `Listener` | `daemon.go:47-53,344,491`; `restart.go:15-21`; `listeners.go:25` | restart status: `restarted`, `unchanged`, `would restart`, `stopped`, `would stop`, `skipped`, `failed` |
| `Scope` | `I/proxy/scope.go:21-36` | `schema`, `team`, `id`, `pid`, `start`, `port`, `build`, `started`, `exe`, `host` |
| `Team`, `Config`, enums | `proxyteam/proxyteam.go:10-92` | kind `interactive`, `single`, `lane`, `nested`, `carried`, `group`, `memory`; host `daemon`, `phase`, `detached`, `ask`; lifetime `shared`, `phase`, `standing`, `ask`; borrow `never`, `idle`, `any`; `MaxReserved` 16 |
| Phase host | `I/proxy/phase/phase.go:15-29` | opens `Scope{Team, ID}` in the process that owns the group |
| `SessionRequest`, `SessionResponse` | `sessions.go:26-32,91-94` | `profiles`, `pid`, `failover_provider`, `fence`, `open` |
| `RetryRequest`, `RetryReply`, `FailureEvent` | `retry.go:20-32`, `failwatch.go:20-26` | — |
| Translation request side | `translate/request.go:13-93,198-212` | `messagesRequest`, `inMessage`, `inTool`, `chatRequest`, `chatMessage`, `chatPart`, `chatToolCall`, `chatTool`, `toolDef` |
| Content block | `translate/translate.go:27-45` | types read: `text`, `thinking`, `image`, `document`, `tool_use`, `tool_result` |
| Stop-reason map | `translate.go:112-124` | `length` → `max_tokens`; `content_filter` → `refusal`; tools used → `tool_use`; else `end_turn` |
| Error-type map | `translate.go:223-244` | 401, 402, 403, 404, 413, 429, 503/529, other 4xx, else |
| Stream state | `translate/stream.go:15-58,172` | `streamer`, `toolState`, `sseFrame`; line cap 32 MiB |
| Server-side search | `translate/websearch.go:24-28,64-73,113,172-175`; `server/websearch.go:21-66` | `WebSearch{MaxUses, Allowed, Blocked}`, `Call`, `Reply`, `ToolResult`, `SearchHit`, `Answer`; 10 rounds, 5 results; backend `I/remote/websearch` |
| Advisor tool | `translate/advisor.go:18`; `router/cooling.go:58-63` | sources `subscription`, `apikey` |

### 0.5 State files

| File | Where | Format today | Registered |
| --- | --- | --- | --- |
| `state/harness/quota.json` | `router/state.go:135` | bare map account → `Entry` (`:55-80`), no schema key | `quota`, Derived, v0 |
| `state/harness/router/route-auto.json` | `router/arm.go:25-47` | `armPicks{schema, picked, recent, roles, tiers}` | `route-auto`, Cache, v1 |
| `state/harness/router/local.json` | `router/local.go:263-280` | `localNote{schema, time, kind, surface, profile}` | `route-local`, Cache |
| `state/harness/router/fit.json` | `catalog/fit.go:43` | `Fit` | `route-fit`, Record |
| `state/harness/router/prices.json` | `catalog/prices.go:40` | `Prices` | `model-prices`, Cache |
| `state/harness/preflight/served-<profile>.json` | `served/cache.go:132` | `Served` | `served-models`, Cache |
| `state/harness/opencode-models-check.json` | `catalog/catalog.go:401` | `checkCacheFile` | `opencode-models-check`, Cache |
| `state/harness/agents-inflight/<marker>` | `inflight/inflight.go:39` | text: account line, transcript line | none |
| `state/harness/proxy.json` | `proxy/daemon.go:55` | `State` | `router-runtime`, Record |
| `state/harness/proxy/scopes/<team>@<id>.json` | `proxy/scope.go:51` | `Scope` | `proxy-scope`, Record |
| `state/harness/proxy/teams.last-good.json` | `proxyteam/load.go:29` | `Config` | registered (`load.go:22`) |
| `state/harness/proxy/used/` | `server/keepalive.go:60` | marker files | none |
| `state/harness/proxy-tokens/` | `proxy/sessions.go:268` | `proxyTokenRecord` | not checked |
| `proxy.log`, `proxy.secret`, `proxy.held`, `proxy.restart-claim`, `proxy.exehash`, `router.spawn`, `router.replace` | `daemon.go:58-61,168`; `restart.go:64,78`; `exehash.go:47`; `sessions.go:141` | text or lock files | none |
| `state/harness/jev/job.json`, `jev-backoff` | `jev/job.go:888`, `jev.go:288` | `remembered` | not checked |
| `state/harness/audit.jsonl` | `I/platform/audit/audit.go:33` | action `router_fallback` | audit's own |

`Entry` fields (`state.go:55-80`): `used_pct`, `window`, `resets_at`, `exhausted_until`, `reason`, `seen`, `checked`,
`check_note`, `auth_reason`, `auth_at`, `discovery`, `deferred`, `discovery_skip`, `unserved`, `model_dead`,
`cooling`, `verified`. Three concerns share the file: quota numbers, rotation history, health.

## 1. Type catalog

Notation: `field  GoType  req|opt  — meaning`. JSON keys are the snake_case field names. Every id is `type X string`
with `Parse*`, `Validate`, `String`. Times are `time.Time`, RFC3339 UTC. Every persisted document starts with
`schema int`.

### 1.1 Ids and small enums (`I/routing/route`, stdlib only)

| Type | Format / values | Example | Replaces |
| --- | --- | --- | --- |
| `Alias` | `opus` (strongest general Claude tier), `sonnet` (balanced), `haiku` (fast), `fable` (frontier) | `sonnet` | `models.AliasNames`; bare strings in `Rows`, `cells`, `TierSlot.Alias` |
| `Tier` | `fast` (little reasoning), `standard` (routine engineering), `deep` (hard reasoning), `frontier` (the strongest model served) | `deep` | `models.TierAliases` keys; `RoutePlan.Tier.Asked` string |
| `Pool` | `claude` (Claude models on Anthropic and Databricks), `native` (first-party Claude, GPT, Gemini rows), `hybrid` (hub agents opencode and copilot), `databricks` (every ready slot on Databricks logins), `auto` (every ready slot in the tier) | `claude` | `providers.Pool*` strings |
| `FallbackMode` | `none` (the requested route only), `pin` (then the agent's own pin, then its record fallback), `agents` (then other agents), `all` (then own-login hops off the arm, ending on Claude) | `agents` | `route.Fallback*` strings; `1/true/yes` is accepted on input as `all` |
| `FallbackScope` | `planned` (the planned login only), `same_login` (every runner on the first pool login), `in_fence` (every pool login the fence allows) | `in_fence` | `router.PolicyKind` (`none`, `same-workspace`, `any-in-fence`) |
| `PolicySource` | `default`, `env` (`AGENT_ERROR_FALLBACK`), `overlay`, `typed` (`--fallback` or a replayed record) | `typed` | `router.PolicySource` |
| `LadderName` | `default`, `databricks` (used when the request is confined to `databricks:<profile>`) | `default` | `providers.Ladder*` |
| `RungRef` | `<LadderName>#<n>`, n 1-based | `default#2` | `Dispatch.rung` int, `rungGroup.rung` |
| `CellKey` | `<AgentID>/<Alias or ModelID>` | `codex/opus` | the two-level `cells` map keys |
| `Dimension` | `price` (cheaper is better), `headroom` (unused share of the quota window), `latency` (blended first-event ms) | `headroom` | `Dimension.Name()` strings |
| `ClassifierID` | `jev` (the local Jev model), `fast` (a small served model), `local` (the last-resort local row), `keywords` (the regex rules; always last, never listed) | `jev` | `providers.Classifier*` |
| `QuotaLevel` | `ok`, `low` (≥ 90 % used), `exhausted` (100 % or a remembered quota denial), `unknown` (no reading, or older than 15 min) | `low` | `stateOK`, `StateLow`, `StateExhausted`, `StateUnknown` |
| `HopRole` | `lead` (the requested or rotated route), `pin` (the agent's own pin), `sibling` (same model, another login), `agent` (another agent), `overflow` (runs only after a quota-class failure), `local` (the last-resort local row) | `sibling` | `Dispatch.{otherRoute, swap, routerChose, quotaOverflow}`, `step.pin`, `LocalHop` |
| `FilterID` | §1.5 | `held` | gate strings |
| `CallID` | `call-<stamp>-<6hex>`, minted by the proxy per client request | `call-20261204T091502.117-a3f09c` | none (log lines only) |
| `TryRef` | `<CallID>#t<n>`, n 1-based | `call-20261204T091502.117-a3f09c#t2` | index into `attemptLadder.rows` |
| `TeamName` | `[a-z][a-z0-9-]*` | `shared` | `Team.Name` |
| `ScopeRef` | `<TeamName>:<id>`; id is a `RunID`, a `DispatchID` or a slot number | `review:run-20261204T081500.000-3fa2c1` | overlay endpoint `<team>:<id>` and file stem `<team>@<id>` (two spellings today) |
| `SlotID` | `<owner pid>.<DispatchID or tool-use id>` | `48211.20261204T091500.002-codex` | in-flight marker file names; `inflight.DispatchPrefix` |
| `SpellingRule` | `anthropic` (bare dashed id), `databricks-serving` (prefix `databricks-`), `dotted` (version with dots: GitHub, ChatGPT), `agy` (dotted, the Gemini CLI's ids) | `dotted` | `catalog.json` `spellings` keys |

`AgentID`, `ProviderID`, `ProfileID`, `LoginID` (`<provider>·<profile>`), `ModelID`, `RouteID`
(`<agent>@<provider>·<profile>/<model>`), `Wire`, `Runner`, `Identity`, `Effort` are the sibling catalogs' types,
homed in `route` (see the conflict table). `LoginID` replaces the "account key" wherever a registry row stands
behind it; the keys with no row (`opencode·<sub>`, `advisor:<source>`) are a `BillingRef` (§1.9).

### 1.2 Routing table (`I/routing/table`)

**`RoutingTable`** — the one merged routing document: built-in defaults plus the owner's overlay. Replaces
`router.RouteTable`, `fileTable`, `providers.Routing`, the routing parts of `ranks.json`, `Registry.AgentPlans`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `routing-table` version |
| `rev` | `string` | derived | sha256 (12 hex) of the merged document; recorded on every `RoutePlan` |
| `weights` | `map[Dimension]float64` | req | must name exactly the three dimensions and sum to 1 |
| `billing` | `map[LoginID]Billing` | req | `subscription`, `credits`, `free` |
| `cells` | `map[AgentID]map[Alias]Cell` | req | what each agent runs for each alias on its own login |
| `subs` | `map[string]map[Alias]Cell` | opt | opencode's own backends by sub id (`zen-free`, `opencode-go`, `github-copilot`, `openai`, `nvidia`) |
| `buckets` | `map[Alias][]ModelID` | req | Databricks model order per alias (today `databricks`) |
| `ladders` | `map[LadderName][]Rung` | opt | fallback order after the wanted agent |
| `pool` | `Pool` | opt | default pool for an untyped dispatch; default `claude` |
| `model_routes` | `map[string][]RouteScope` | opt | per alias or model id: which logins may serve it, in order |
| `served_aware` | `bool` | opt | pick Databricks models from the fresh listing; default false |
| `claude_anywhere` | `bool` | opt | score claude into the first rung it beats; default false |
| `classifier` | `[]ClassifierID` | opt | backend order; absent = `[jev, fast]`; `[]` = keywords only |
| `tiers` | `map[Tier]TierRule` | req | capability each tier needs and its rotation rule |
| `ranks` | `[]RankRule` | req | ordinal facts per model pattern, first match wins |
| `local` | `LocalRule` | req | the last-resort local hop's rollout |
| `spend_cap` | `SpendCap` | opt | exists today; unset = off |
| `opencode` | `OpencodeRule` | opt | `ladder []string`, `work_repo_markers []string`, `free_tiers []Alias` (never `opus`), `free_first_output` duration |
| `agent_plans` | `map[AgentID][]AgentPlan` | opt | `{id, tier, provider}`: sign-in plans shown by `configure` |
| `agent_plan_format` | `string` | opt | template over `{provider} {mode} {tier} {id}` |

| Sub-type | Fields | Replaces |
| --- | --- | --- |
| `Cell` | `model ModelID` req; `effort Effort` opt; `login LoginID` opt (empty = the agent's pinned login); `price Price` opt | `router.Cell`, `providers.RouteCell` (`account_key` → `login`) |
| `Price` | `in`, `cached_in`, `out float64` USD per 1M tokens | `router.Price`, `providers.Price`; the usage catalog owns cost arithmetic |
| `Rung` | `agent AgentID` opt; `provider ProviderID` opt (one of the two req); `models []ModelID` opt | `providers.Rung` |
| `RouteScope` | `provider ProviderID` req; `profile ProfileID` opt (absent = any profile) | the `provider:profile` string with `auto` |
| `TierRule` | `alias Alias` req; `need int` 1–5 req; `min`, `max`, `max_cost int`; `only`, `skip []string` (rank patterns); `defer_cost`, `defer_turns int` | `ranks.json` `tiers` + `rotation`; `models.TierAliases` |
| `RankRule` | `match string` (glob with one trailing `*`) req; `capability`, `speed`, `cost int` 1–5 req; `rotate *bool` | `catalog.Rank` |
| `LocalRule` | `stage LocalStage` (`off`, `shadow` — decided and logged, never run; `last` — run after every other hop); `tiers []Tier`; `lead_every int`; `max_prompt int` tokens | `catalog.localRule`, `agent.localRules` |
| `SpendCap` | `session_usd`, `day_usd *float64` | `providers.SpendCap` |

Load: `table.Load(defaults, overlay []byte) (RoutingTable, error)`; an overlay key replaces the default's value at
that key (a ladder by name, a cell by `CellKey`, `weights` whole), `null` removes it. Validation is the existing
rule set (`validateRouting`, `validateLadders`, `routing.go:247-330`) against typed ids, so an unknown agent, alias,
provider or pool fails at load with the nearest valid value.

### 1.3 Model catalog (`I/routing/models`)

**`ModelCatalog`**: `schema int`; `aliases map[Alias]ModelID` (which Claude id each alias means now);
`words map[string]ModelID` (other family words such as `astra`, kept apart from `Alias` — today both sit in
`model_alias`); `spellings map[SpellingRule]Spelling`; `models []ModelSpec`.

**`ModelSpec`** — one model. Replaces `models.entry`, the `ServedModel` limit fields as the static fallback, and
the per-id parts of `catalog.ModelEntry`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `id` | `ModelID` | req | canonical dashed id (`claude-sonnet-5-5`) |
| `name` | `string` | opt | display name |
| `family` | `Family` | req | `claude`, `gpt`, `gemini`, `other` |
| `family_name` | `string` | opt | vendor family word when `other` (`grok`, `kimi`, `qwen`, `glm`, `gpt-oss`) |
| `version` | `string` | opt | dashed version a dotted spelling turns into dots |
| `thinking` | `bool` | opt | takes a reasoning effort |
| `wires` | `[]Wire` | opt | dialects the model is served over; absent = any. Replaces `responses_only` (= `[responses]`) and `chat_only` (= `[openai]`) |
| `limits` | `Limits{context, output int}` | opt | tokens; 0 = unknown, never guessed |
| `window_1m` | `bool` | opt | the `[1m]` client marker is kept (opus and sonnet 4.x only) |
| `spelled` | `map[SpellingRule]string` | opt | exact wire id where the rule is wrong (today `wire`) |
| `efforts` | `map[AgentID][]Effort` | opt | efforts that agent's CLI accepts for this model; absent = the agent's default list |
| `use` | `UseCase` | opt | picker label; computed when absent |

**`Spelling`**: `prefix string`, `dotted bool`. `Spell(id ModelID, rule SpellingRule) string` and
`Resolve(wire string) (ModelID, bool)` are the only two conversions; which rule a login uses is a registry fact
(`anthropic` rows: `anthropic`; Databricks: `databricks-serving`; GitHub and ChatGPT: `dotted`; agy: `agy`).

**`EffortRule`** (per agent; `I/routing/agentid`): `agent AgentID`; `accepts []Effort` (the CLI's own scale);
`carrier EffortCarrier` — `flag` (a CLI flag or config key), `suffix` (a trailing model-id component: gemini),
`settings` (Claude Code `modelSettings`), `body` (a request field the proxy may strip), `none`;
`clamp map[Effort]Effort` (harness level → nearest accepted). Replaces `RouteFacts.EffortSuffix`, `nativeEfforts`,
`models.ModelSettings`, `stripGeminiEffort` (`I/proxy/server/effort.go:22`) as scattered rules.

### 1.4 Quota, rotation, latency, slots (`I/routing/quota`, `I/routing/slots`)

Health (auth marks, verdicts, unserved, model-dead, cooling) is access's `LoginState`; this area keeps numbers and
history only.

**`QuotaFile`** (`quota` v1): `schema int`; `logins map[LoginID]QuotaEntry`.

| `QuotaEntry` field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `used_pct` | `float64` | req | share of the window used |
| `window` | `string` | opt | the vendor's window name (`5h`, `weekly`) |
| `resets_at` | `time.Time` | opt | |
| `seen` | `time.Time` | req | last reading |
| `checked` | `time.Time` | opt | last refresh that recorded no reading |
| `check_note` | `string` | opt | why that refresh recorded nothing |
| `source` | `QuotaSource` | req | `headers` (rate-limit response headers), `vendor_api` (a usage endpoint), `denial` (inferred from a 402 or quota 429), `none` |

`exhausted_until` and `reason` become `Reach: held`, `Reason: quota`, `held_until` on the login (access §6).
`QuotaLevel` is derived from `used_pct` and `seen`, never stored.

**`RotationFile`** (`rotation` v1) — pick history only; rebuildable. `schema int`;
`logins map[LoginID]time.Time` (last auto pick; today `picked`); `pending map[LoginID][]time.Time` (picks inside
20 s that have not registered a slot yet; today `recent`); `roles map[Role]map[RouteID]time.Time`;
`tiers map[Tier]map[RouteID]time.Time`; `models map[LoginID]map[string]RotationMark`.
**`RotationMark`**: `picked time.Time`; `deferred int` (turns a dear model sat out); `skip_until time.Time`
(owner or probe marked it unusable, 7 days). Replaces `armPicks` and `Entry.{Discovery, Deferred, DiscoverySkip}`.

**`LatencyView`** (derived, not stored here): `map[LoginID]map[ModelID]int64` blended first-event ms `(p50+p95)/2`,
folded from the usage ledger (`router/latency.go:35-38`). The usage catalog owns the ledger.

**`FitFile`** (`route-fit`): unchanged shape; `FitCell.agent` is an `AgentID`, `alias` an `Alias`.

**`Slot`** (`I/routing/slots`) — one unit of concurrency held on a login. Replaces the in-flight marker file,
`inflight.Claim`, `inflight.Leaf`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 1 |
| `id` | `SlotID` | req | |
| `owner` | `int` | req | pid of the session or batch that owns it |
| `owner_start` | `string` | req | process start token, guards pid reuse |
| `login` | `LoginID` | opt | empty = counts toward the machine total only |
| `n` | `int` | req | slots held, default 1 |
| `dispatch` | `DispatchID` | opt | |
| `transcript` | `string` | opt | the session transcript the spawn belongs to (feeds the prune) |
| `claimed_at` | `time.Time` | req | |

**`SlotLimits`**: `total int` = min(24 × logins available, 4 × CPUs); `per_login map[LoginID]int` (a profile's
`concurrency`, else 24). `SlotSnapshot`: `total int`, `per map[LoginID]int`. Values unchanged
(`limiter.go:458-486`). The per-key limit of 4 for one batch (`retry.DefaultPerKey`) and the local row's single
slot stay where they are; nothing is added.

### 1.5 The selection decision (`I/routing/pick`)

**`RouteAsk`** — the pure function's request input: `agent AgentID` opt; `overlay agentconfig.Overlay` (the R36
request schema; route keys, `fallback`, `pool`, `tier`, `runner`); `task string` opt (classified when `tier` is
unset); `tools bool`; `prompt_tokens int`; `parent *ParentRoute{fence Fence, carried bool, replay *RoutePlan}`;
`session string` opt (the affinity key, §8 D6). Replaces `agent.RouteReq`, `ModelQuery`, `router.PickOpts`
function fields.

**`HealthView`** — the read-only snapshot a decision is made from: `at time.Time`;
`logins map[LoginID]LoginState` (access C1); `quota QuotaFile`; `rotation RotationFile`; `latency LatencyView`;
`slots SlotSnapshot`; `fit FitFile`; `local LocalProbe`. Loading it is the only I/O; `pick.Plan` reads nothing else.

**`RoutePlan`** (`route-plan` v1, wire and embedded in `Dispatch.plan`) — the one explainable record. Replaces
`router.PickResult`, `agent.Chain`, today's `agent.RoutePlan`, `agent.ModelRoute`, `catalog.Choice`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 1 |
| `at` | `time.Time` | req | |
| `ask` | `RouteAsk` | req | what was asked, as resolved inputs (no ambient lookups after this) |
| `basis` | `Basis` | req | `{table_rev string, inventory_at, health_at time.Time}`: the inputs' identities |
| `tier` | `TierVerdict` | req | |
| `pool` | `Pool` | req | |
| `ladder` | `LadderName` | req | |
| `fence` | `route.Fence` | req | `{profiles, open}` |
| `fallback` | `FallbackPolicy` | req | `{mode FallbackMode, scope FallbackScope, source PolicySource}` |
| `weights` | `map[Dimension]float64` | req | copied from the table so the scores can be re-derived |
| `candidates` | `[]Candidate` | req | every route considered, admitted or dropped |
| `hops` | `[]PlannedHop` | req | the admitted routes in run order; `hops[0]` is the pick |
| `misses` | `[]Miss` | opt | access's type: an asked route absent from the `Inventory` |
| `notes` | `[]string` | opt | substitutions said aloud (`fable` absent → `opus`) |

**`TierVerdict`**: `asked Tier` opt (typed on the brief or overlay); `classified Tier` opt; `by ClassifierID` opt;
`confidence float64` opt; `ms int64` opt; `tried []ClassifierTry{by ClassifierID, outcome string, ms int64}` (each
backend in order: `ok`, `off`, `training`, `timeout`, `bad_response`, `down`); `alias Alias` req (what hops run);
`stepped bool` (no model at the needed capability; the strongest below it was taken). Replaces
`routeplan.Tier{Asked, Signal, Alias, Note}`, `jev.Result`, `complexity`.

**`Candidate`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `route` | `route.Resolved` | req | fully resolved, or with empty `profile`/`model` when dropped before resolution |
| `source` | `CandidateSource` | req | `request` (the typed route), `pin` (the agent record), `record_fallback`, `cell` (a table cell), `rung` (a ladder rung), `bucket` (a Databricks alias bucket), `rotation` (the role or tier rotation), `sibling` (same model on another login), `sub` (an opencode backend), `local` |
| `rung` | `RungRef` | opt | |
| `quota` | `QuotaLevel` | req | |
| `billing` | `Billing` | req | |
| `reach` | `Reach` | req | from the `Inventory` row |
| `filters` | `[]FilterResult` | req | every filter applied, in order; the first failing one drops the candidate |
| `scores` | `map[Dimension]float64` | opt | set when it passed every filter |
| `total` | `float64` | opt | weighted sum |
| `rank` | `*RankRule` | opt | the pattern that matched, for a rotation candidate |
| `fit` | `float64` | opt | learned success score, when live |
| `admitted` | `bool` | req | |
| `order` | `int` | opt | position in `hops`, 1-based |

**`FilterResult`**: `filter FilterID`, `pass bool`, `reason Reason` opt (access's enum), `detail string` opt.

`FilterID` values (each is a check that exists today; none is new):

| Value | Drops a candidate when | Today |
| --- | --- | --- |
| `row` | no table cell for the agent at the alias | `gateRow` |
| `off` | the agent has no profile set | `GateOff` |
| `available` | the agent's binary or login is missing | `GateAvailable`, `PickOpts.Configured` |
| `account` | the login cannot be named (an unpinned GitHub account) | `gateAccount`, `copilotUnpinned` |
| `login` | the login is `needs_login` or `rejected` | `GateAuth`, `withoutAuthMarked` |
| `exhausted` | quota level `exhausted` | `GateExhausted` |
| `held` | the login or the model on it is `held` now | `Cooling`, `ModelDead`, `tierUnusable` |
| `unserved` | a fresh listing lacks the model, or it is not ready | `ListedNotReady`, `unservedMarked` |
| `dropped` | the owner dropped the id | picker drops |
| `family` | the agent cannot run the model's family | `bucketRunnable` |
| `wire` | the agent needs a wire the model is not served over (codex needs `responses`) | `bucketRunnable`, the `wire` preflight check |
| `tools` | the run calls tools and the model's probe refused them | `catalog.Candidate.Tools == "no"` |
| `rank` | capability or cost outside the tier's rule, or `rotate: false` under auto | `rotationRule.admitsRank` |
| `fence` | the profile is outside the fence | `Fence.Allows`, `RoutePlan.fenceErr` |
| `arm` | outside a `databricks:<profile>` confinement | `pickLadder.arm`, skip text `outside databricks:<p>` |
| `scope` | `model_routes` does not list the login for this model | `ModelRoutes` |
| `mode` | the fallback mode does not admit this hop role | `Policy.Agents`, `OffArm` |
| `free` | a free backend at `opus`, or on a work repo | `gateFree` |
| `runner` | the runner cannot run there (Pi off Databricks, Pi barred) | `RoutePlan.Barred`, `planRunners` |
| `local` | local stage is not `last`, the tier is not listed, or the prompt exceeds `max_prompt` | `LocalHop.Barred` |
| `duplicate` | the same `RouteID` and effort is already admitted | `dedupeCandidates` |

**`PlannedHop`**: `n int` (1-based); `route route.Resolved`; `role HopRole`; `candidate int` (index into
`candidates`); `after []ErrorKind` opt (`overflow`: `[quota]`; `local`: any). Replaces `PlanHop`, `Workspace`,
`Runner`, `ChainHop`, `agent.Dispatch`'s private flags.

`pick.Plan(ask RouteAsk, inv Inventory, t RoutingTable, h HealthView) RoutePlan` is pure. `gateway resolve` calls
it and prints; `agents dispatch` calls it, stores the result in `Dispatch.plan` and walks `hops`. A `--retry`
replays `ask.parent.replay`. Rotation history moves only when a dispatch commits its plan
(`rotation.Stamp(plan.hops[0])`), never on a resolve.

### 1.6 Neutral message model (`I/proxy/msg`, stdlib only)

One in-memory form that every dialect decodes to and encodes from.

**`msg.Request`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `model` | `string` | req | as the client spelled it; the walker sets the wire spelling per try |
| `system` | `[]Block` | opt | |
| `messages` | `[]Message` | req | |
| `tools` | `[]ToolDef` | opt | |
| `tool_choice` | `ToolChoice` | opt | `{mode ToolMode, name string, parallel *bool}`; `ToolMode`: `auto`, `any` (must call one), `tool` (must call `name`), `none` |
| `max_output` | `int` | opt | |
| `sampling` | `Sampling` | opt | `{temperature, top_p *float64, top_k *int, stop []string}` |
| `stream` | `bool` | opt | |
| `thinking` | `*ThinkingSpec` | opt | `{effort Effort, budget_tokens int}` |
| `user` | `string` | opt | opaque end-user id |
| `count_only` | `bool` | opt | a token-count call |
| `extras` | `map[string]json.RawMessage` | opt | dialect-only top-level keys, `"<wire>.<key>"`, returned on a same-dialect encode |

**`Message`**: `role Role` (`system`, `user`, `assistant`, `tool`), `blocks []Block`.

**`Block`** — one content unit; exactly one payload matches `kind`.

| `BlockKind` | Payload | Meaning |
| --- | --- | --- |
| `text` | `text string` | |
| `thinking` | `thinking {text, signature string, redacted bool}` | model reasoning; `signature` is only valid for the vendor that minted it |
| `image` | `media {mime, data (base64), url, file_id string}` | |
| `document` | `media` + `doc {title string, text string}` | a PDF, a URL or inline text |
| `tool_call` | `call {id, name string, args json.RawMessage, signature string, raw_args string}` | `raw_args` holds arguments that were not a JSON object |
| `tool_result` | `result {call_id string, blocks []Block, error bool}` | `error: true` is a failed tool result the model is meant to read |
| `server_call`, `server_result` | `server {kind ServerTool, id string, input, output json.RawMessage, error string}` | a tool the vendor or the proxy ran |
| `refusal` | `text` | the model declined |

Every block may carry `cache CacheHint` (`none`, `ephemeral_5m`, `ephemeral_1h`) and `extras`.

**`ToolDef`**: `name`, `description string`; `schema json.RawMessage`; `kind ToolKind` — `function` (the client runs
it), `server` (the vendor or the proxy runs it); `server *ServerSpec{tool ServerTool, max_uses int, allowed,
blocked []string, model string, max_tokens int}`. `ServerTool`: `web_search`, `advisor`, `other`.

**`msg.Response`**: `id`, `model string`; `blocks []Block`; `stop StopReason`; `stop_sequence string`; `usage Usage`.

**`StopReason`**: `end_turn` (finished), `max_tokens` (output cap), `stop_sequence`, `tool_use` (waiting on tool
results), `refusal` (declined or filtered), `pause_turn` (a server tool loop paused), `error` (the stream broke).

**`StreamEvent`** (named so, because orchestration's `EventType` is the dispatch stream): `type StreamEventType`,
`index int`, `block *Block` (on start), `delta Delta{text, thinking, signature, args string}`, `stop StopReason`,
`usage *Usage`, `error *ReachError`. `StreamEventType`: `message_start`, `block_start`, `delta`, `block_stop`,
`message_delta` (stop reason and final usage), `message_stop`, `ping`, `error`.

**`Usage`** is the orchestration catalog's type; the counts the codecs fill are `input` (fresh prompt tokens),
`output`, `cache_read`, `cache_write`, `cache_write_1h`, `reasoning` (`ledgerUsage`, `server/usage.go:35`). The
usage catalog (in progress) owns cost and the ledger; these six names must match its row.

**`Codec`** — one per `Wire` (`I/proxy/dialect/<wire>`):

```go
type Codec interface {
    Wire() route.Wire
    DecodeRequest(body []byte) (msg.Request, Report, error)
    EncodeRequest(r msg.Request, t Target) (body []byte, path string, rep Report, err error)
    DecodeResponse(body []byte) (msg.Response, Report, error)
    EncodeResponse(r msg.Response) ([]byte, error)
    DecodeStream(r io.Reader) iter.Seq2[msg.StreamEvent, error]
    EncodeStream(w io.Writer, flush func()) StreamWriter
    DecodeError(status int, body []byte) ReachError
    EncodeError(e ReachError) (status int, body []byte)
}
```

`Target` here is `{model ModelSpec, wire_model string, login LoginID, family Family}`. `Report`, `Loss` and
`LossKind` are access's types, moved to a shared stdlib package `I/platform/loss` so neither `vendorcfg` nor
`proxy` imports the other; `LossKind` gains `unsupported` (the target has no form and a silent drop would change
the meaning; the try fails with `ErrorKind: usage`).

Dialect wire types, each a plain struct set in its codec package:

| Dialect (`Wire`) | Request | Message / part | Tool call / result | Stream events | Usage | Stop field | In the code today |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `anthropic` | `MessagesRequest` | `Message{role, content []ContentBlock}`; block types `text`, `thinking`, `redacted_thinking`, `image`, `document`, `tool_use`, `tool_result`, `server_tool_use`, `web_search_tool_result` | `tool_use {id, name, input}` / `tool_result {tool_use_id, content, is_error}` | `message_start`, `content_block_start`, `content_block_delta` (`text_delta`, `input_json_delta`, `thinking_delta`, `signature_delta`), `content_block_stop`, `message_delta`, `message_stop`, `ping`, `error` | `input_tokens`, `output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens` | `stop_reason` | request and stream structs (`request.go:13-48`, `stream.go:60-128`); response built as maps (`response.go:24-45`) |
| `openai` (chat) | `ChatRequest` | `ChatMessage{role, content string or []ChatPart}`; parts `text`, `image_url` | `tool_calls[] {id, type, function {name, arguments}}` / a `tool` role message with `tool_call_id` | `chat.completion.chunk` with `choices[].delta {content, refusal, tool_calls}`, `finish_reason`, a trailing `usage` chunk, `[DONE]` | `prompt_tokens`, `completion_tokens`, `prompt_tokens_details {cached_tokens, cache_write_tokens}` | `finish_reason` | full (`request.go:50-93`, `response.go:10-21`, `stream.go:15-28`) |
| `responses` | `ResponsesRequest{input []Item, instructions, tools, reasoning {effort}, max_output_tokens}` | items `message` (parts `input_text`, `input_image`, `output_text`, `refusal`), `reasoning` | `function_call {call_id, name, arguments}` / `function_call_output {call_id, output}` | `response.created`, `response.output_item.added`, `response.output_text.delta`, `response.function_call_arguments.delta`, `response.output_item.done`, `response.completed`, `response.failed`, `error` | `input_tokens`, `output_tokens`, `input_tokens_details.cached_tokens`, `output_tokens_details.reasoning_tokens` | `status` + `incomplete_details.reason` | passthrough only; usage scraped from the tail (`passthrough.go:500-512`) |
| `gemini` | `GenerateContentRequest{contents, systemInstruction, tools, toolConfig, generationConfig}` | `Content{role, parts}`; parts `text`, `inlineData`, `fileData`, `thought`, `thoughtSignature` | `functionCall {name, args}` / `functionResponse {name, response}` | a stream of `GenerateContentResponse` chunks | `usageMetadata {promptTokenCount, candidatesTokenCount, cachedContentTokenCount, thoughtsTokenCount}` | `finishReason` | passthrough only; `geminiUsage` (`usage.go:148`); `GeminiSchema` and `thoughtSignature` handled inside the chat path (`request.go:89-96,576`) |

Stop-reason mapping:

| `StopReason` | anthropic | openai chat | responses | gemini |
| --- | --- | --- | --- | --- |
| `end_turn` | `end_turn` | `stop` | `completed` | `STOP` |
| `max_tokens` | `max_tokens` | `length` | `incomplete` / `max_output_tokens` | `MAX_TOKENS` |
| `stop_sequence` | `stop_sequence` | `stop` (indistinguishable) | — | `STOP` |
| `tool_use` | `tool_use` | `tool_calls`, or `stop` with calls present (Gemini over chat, `translate.go:112`) | `completed` with a `function_call` item | `STOP` with a `functionCall` part |
| `refusal` | `refusal` | `content_filter`, or a `refusal` field | `incomplete` / `content_filter` | `SAFETY`, `RECITATION`, `PROHIBITED_CONTENT` |
| `pause_turn` | `pause_turn` | — | — | — |

What cannot be translated, and how it is reported:

| From → to | Item | What happens | Today | Reported as |
| --- | --- | --- | --- | --- |
| anthropic → openai, gemini | `thinking` blocks in history | left out | dropped silently (`request.go:524`) | `dropped` `messages[i].thinking` |
| openai, gemini → anthropic | upstream reasoning text | left out: the client needs a signature only Anthropic can mint | dropped (`translate.go:2`) | `dropped` `response.reasoning` |
| anthropic → openai | PDF or URL `document` | no form | 400 text (`request.go:366-376`) | `unsupported` `messages[i].document` |
| anthropic → openai | image inside a `tool_result` | moved to the next user turn | done (`request.go:397`) | `degraded` |
| anthropic → openai | `tool_result.is_error` | text prefixed `[tool error]` | done (`request.go:412`) | `degraded` |
| anthropic → openai | `cache_control` | left out | dropped silently | `dropped` `cache` |
| anthropic → openai | `top_k` | left out | dropped silently | `dropped` `sampling.top_k` |
| anthropic → openai reasoning models | `temperature`, `top_p`, `stop` | left out; `max_tokens` sent as `max_completion_tokens` | done (`request.go:240-244`) | `dropped` |
| any → any | `max_output` above the model's limit | clamped to `limits.output` | done (`request.go:236-239`) | `degraded` |
| anthropic → openai | server tool `web_search`, `advisor` | replaced by a function; the proxy runs it (§1.7) | done (`request.go:284-287`) | `degraded` `tools[n]` (`detail: bridged`) |
| anthropic → openai | other server tools | no form | dropped silently (`request.go:288-290`) | `unsupported` when `tool_choice` names it, else `dropped` |
| anthropic → gemini (over chat) | JSON Schema keywords Gemini refuses | schema rewritten | `GeminiSchema` (`request.go:576`) | `degraded` `tools[n].schema` |
| anthropic → gemini (over chat) | replayed tool calls without a thought signature | sent with the vendor's skip marker | `SkipThoughtSignature` (`request.go:96`) | `degraded` |
| openai → anthropic | tool arguments that are not a JSON object | kept under `_raw_arguments` | done (`response.go:48-58`) | `degraded` `call.raw_args` |
| openai → anthropic | `stop` vs `stop_sequence` | cannot be told apart | reads `end_turn` | `degraded` |
| openai → anthropic | 1-hour cache writes | chat reports one cache-write count | folded into `cache_write` | not reported (usage note) |
| anthropic client → `responses` upstream | whole request | no codec today | 400 (`server.go:647-650`) | `unsupported` until the codec exists (D5) |
| any → any | `count_only` on a login with no count endpoint | answered locally at about 4 characters per token | `CountTokens` (`translate.go:154`) | `degraded` `count.estimated` |
| any | Claude Code's billing header block in `system` | removed (defeats upstream prefix caches) | done (`request.go:264`) | not a loss: harness-added text |

Report channel: the `Call` record's `losses` (§1.7), and one response header `X-Claude-Code-Losses` holding
`<kind>:<path>` pairs (names only, no content). `unsupported` fails the try with a 400 whose message names the
path and the wire that can carry it. `dropped` and `degraded` never fail a request.

### 1.7 Proxy call, try, upstream (`I/proxy/ladder`, `I/proxy/upstream`)

**`Call`** — one client request to the proxy and everything tried for it. One JSONL line when it ends.
Replaces `reqMeta`, the `proxy.log` request line, `audit router_fallback` entries, `prevStatus`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `proxy-call` version |
| `id` | `CallID` | req | |
| `at` | `time.Time` | req | first byte in |
| `dispatch` | `DispatchID` | opt | from the `/d/<tag>` path segment |
| `token` | `TokenID` | opt | the session token's nonce (access T11); never the token |
| `client` | `AgentID` | opt | from the token's `a` claim (access D8), else the agent header |
| `kind` | `CallKind` | req | `messages`, `messages_tiny` (no tools, `max_tokens` ≤ 64), `count_tokens`, `responses`, `chat`, `gemini`, `advisor` (a consultation the proxy made for the advisor tool), `other` |
| `asked` | `Asked` | req | `{profile ProfileID, model string, wire Wire, stream bool}` |
| `ladder` | `[]TryTarget` | req | the tries planned, in order |
| `tries` | `[]Try` | req | what ran |
| `served` | `TryRef` | opt | the try that answered |
| `status` | `int` | req | HTTP status relayed to the client |
| `losses` | `[]Loss` | opt | translation report |
| `tools` | `[]ToolRound` | opt | server-side tool rounds |
| `usage` | `*Usage` | opt | |
| `first_ms`, `ms` | `int64` | opt | first client byte, total |

**`TryTarget`**: `login LoginID`, `model ModelID`, `wire_model string`, `wire Wire`,
`why TryWhy` — `asked` (the `/p/<profile>` target), `registry_fallback` (the registry's `fallback` list),
`sibling` (same provider, the token allows failover), `demotion` (the model is quota-dead for this key; the next
slot down), `tpm_spare` (one extra sibling after a per-minute-token 429); `held bool` (sorted last because it is
cooling). Replaces `attemptLadder.rows`, `coolingFrom`, `passthroughHop`, `tpmSpareSlot`.

**`Try`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `n` | `int` | req | 1-based; `TryRef` = `<CallID>#t<n>` |
| `target` | `TryTarget` | req | |
| `mode` | `TryMode` | req | `relay` (same dialect, bytes passed through), `translate` (through `msg`), `local` (answered by the proxy: a token estimate) |
| `http_status` | `int` | opt | upstream status; 0 = no response |
| `outcome` | `TryOutcome` | req | `answered` (bytes went to the client), `moved_on` (failed before any byte; the next try runs), `refused` (not sent: a gateway-only id, spend cap, no credential), `final` (failed and the walk ended: bytes already sent, the client hung up, the primary's refusal, or the last try) |
| `error` | `*ReachError` | opt | classified; carries `Kind ErrorKind`, `Status Reach`, `Reason`, `HTTPStatus`, `RetryAfter` |
| `hold` | `*Hold` | opt | the hold this try wrote: `{scope HoldScope, until time.Time}`; `HoldScope`: `login`, `model` |
| `ms` | `int64` | req | |

**`ReachError` additions this area needs** (access T32): field `Kind ErrorKind`; `Reason` values `tpm` (under
`held`: a per-minute-token limit on one model), `gateway_only` (under `unserved`: reachable only through Unity AI
Gateway, which is never routed to), `deprecated` (under `unserved`: 400 `This endpoint <id> is deprecated`),
`proxy_down` (under `unreachable`: the loopback proxy refused or reset; never a login fault),
`should_not_retry` (the upstream sent `x-should-retry: false`). Classification table (one function,
`upstream.Classify`):

| Upstream result | `ErrorKind` | `Reach` / `Reason` | Walker does |
| --- | --- | --- | --- |
| 2xx | — | `ok`, proof `live` | answer |
| 401, 403, Databricks 400 invalid token | `auth` | `rejected` / `http_401`, `http_403`, `invalid_token` | re-mint once; then mark the login and move on |
| 429 with Retry-After, no quota text | `rate_limit` | `held` / `http_429` (login) | hold until Retry-After (default and cap as today), move on |
| 429 `REQUEST_LIMIT_EXCEEDED` "tokens per minute" | `rate_limit` | `held` / `tpm` (model) | hold the model, one `tpm_spare` sibling |
| 429 or 402 with quota wording | `quota` | `held` / `quota` (model, 30 min) | insert the `demotion` target next |
| 500, 502, 503, 504, 529 | `transient` | `unreachable` / `http_5xx` | move on; rank the remaining siblings once |
| dial, TLS, timeout | `transient` | `unreachable` / `transport` | move on |
| 400 or 413 with overflow wording | `context` | none (the login is fine) | final; the dispatch re-picks |
| 400 deprecated endpoint | `fatal` | `unserved` / `deprecated` | mark, final |
| Unity gateway 403 | `fatal` | `unserved` / `gateway_only` | final on the primary; skipped on a sibling |
| content policy refusal | `fatal` (`FailKind: policy`) | none | final; no hold |
| other 4xx | `usage` | none | final |
| client hung up | `canceled` | none | final; no hold, no failover recorded |

Only `auth`, `rate_limit`, `quota` and `transient` move to the next try, and only while no byte has reached the
client (`noRetry`, `server.go:383-395`). `context`, `usage`, `fatal` and `canceled` never write a hold: that is the
non-tripping class.

**`ToolRound`** — one round of a server-side tool loop: `n int`; `tool ServerTool`; `call_id string`;
`query string` (search) ; `outcome ToolOutcome` — `ok`, `error` (the backend failed; the model receives a
`tool_result` with `error: true` and the code below, and the round is not charged against `max_uses`),
`limit` (`max_uses` reached); `code string` (`too_many_requests`, `invalid_tool_input`, `max_uses_exceeded`,
`query_too_long`, `unavailable`); `hits int`; `ms int64`. Replaces `searchJob`, `translate.Answer` counters.
Bounds unchanged: 10 rounds, 5 results per search, one recovery round per enabled tool (`websearch.go:21-22,69-78`).

**`upstream.Caller`** — how the walker reaches one login:

```go
type Caller interface {
    Do(ctx context.Context, t TryTarget, wire route.Wire, body []byte, hdr http.Header) (*http.Response, error)
}
type TokenCounter interface { CountTokens(ctx context.Context, t TryTarget, body []byte) (int, error) }
type FileUploader interface { Upload(ctx context.Context, t TryTarget, name string, data []byte) (string, error) }
type Lister       interface { List(ctx context.Context, login route.LoginID) (Served, error) }
type NativeSearch interface { SearchTool(t TryTarget) (json.RawMessage, bool) }
```

Optional interfaces are found by type assertion on the `Caller` returned by `upstream.For(profile)`. Callers are
built from registry rows (data), one implementation per auth and surface: `anthropic`, `databricksServing`,
`openaiCompatible`, `genai`, `ownLogin` (relays the client's own credential), `local`. Nothing wraps a `Caller`.

### 1.8 Proxy runtime: daemon, scope, team (`I/proxy`, `I/proxy/team`)

**`ProxyState`** (`proxy-runtime`; today `State`, format `router-runtime`): `schema`, `pid`, `port`, `started`,
`exe` (sha256 of the binary), `status ProxyStatus`.

**`Scope`** (`proxy-scope`): `schema`; `ref ScopeRef`; `team TeamName`; `id string`; `pid`; `start`; `port`;
`build`; `started`; `exe`; `host TeamHost`. Unchanged apart from typed fields.

**`Team`** (`proxy-teams`): `name TeamName` req; `kinds []WorkKind`; `host TeamHost` req; `lifetime Lifetime`
(derived from `host`, kept for display); `reserved int` (0–16); `borrow Borrow`; `fallback []TeamName` (the last is
the default team); `default bool`.

| Enum | Values |
| --- | --- |
| `WorkKind` (today `Kind`) | `interactive` (a session, status line, doctor, editor: not a dispatch), `single` (a dispatch with no run and no parent), `lane` (its work dir is a linked worktree), `nested` (it has a parent dispatch), `carried` (its parent is a carry record), `group` (it belongs to a run: `Trace.run` set), `memory` (a memory job) |
| `TeamHost` | `daemon` (the shared daemon on `proxy.json`), `run` (in-process in the process that owns the run; today `phase`), `detached` (a standing `gateway proxy --serve --scope` process), `ask` (in-process in the dispatch itself) |
| `Lifetime` | `shared`, `run` (today `phase`), `standing`, `ask` — one per host |
| `Borrow` | `never`, `idle` (serves another team's overflow with no request in flight), `any` |
| `ProxyStatus` | `starting`, `serving`, `draining` (refuses new requests), `stopped` |

`WorkKind` is computed from `Trace` (`run` set → `group`; `parent` set → `nested`; …) instead of from
`Facts{Interactive, Group, Memory, Carried, Nested, Lane}`.

**`ProxyRoute`** (in `Envelope.transport`): `team TeamName`, `scope ScopeRef` opt, `base string`,
`skipped []ProxySkip{scope ScopeRef, why string}` — the team route walk
(`skills/subagent-workflows/references/agent-runtime.md` → Proxy routes).

## 2. Carrier table

| # | Artifact | Path pattern | Format | Why | Single writer | Readers | Schema key |
| --- | --- | --- | --- | --- | --- | --- | --- |
| R1 | Routing defaults | `I/assets/routing/table.json` (embedded) | JSON | machine-read built-ins, diffable in review; one file where three exist | repo commit | `table.Load` | `schema`; `routing-table` |
| R2 | Routing overlay | vault bucket `overlay`, key `routing` | JSON document | names the owner's profiles, so it stays out of the public repo; same replace-by-key rule as `providers` | `configure routing` verbs | `table.Load`, the proxy (reloaded on vault mtime, as today `handlers.go:275`) | `schema` in the document; `routing-overlay` (Store) |
| R3 | Model catalog defaults | `I/assets/models/catalog.json` (embedded) | JSON | as R1 | repo commit | `models.Load` | `schema`; `model-catalog` |
| R4 | Model catalog additions | vault `overlay`, key `models` | JSON document | per-profile model names; replace by `ModelID`, `null` drops | `models discover --apply`, `models drop`, `configure models` | `models.Load`, pickers | `model-overlay` (Store); folds `picker-additions`, `discovery-models`, the opencode menu |
| R5 | Classifier question | `I/assets/routing/tier-question.json` | JSON | sent verbatim to the classifier | repo commit | `classify` | `schema` (add) |
| R6 | Quota numbers | `state/harness/routing/quota.json` | JSON | small, rewritten whole | `quota.Record` (called by the proxy's header reader and by vendor usage refreshes) | `pick.LoadHealth`, status line, doctor | `schema` 1; `quota` (Cache) |
| R7 | Rotation history | `state/harness/routing/rotation.json` | JSON | rebuildable tie-break history | `rotation.Stamp` (the dispatching process, when it commits a plan) | `pick.LoadHealth` | `schema` 1; `rotation` (Cache) |
| R8 | Fit | `state/harness/routing/fit.json` | JSON | learned, not rebuildable after the 7-day sweep | `models learn` | `pick.LoadHealth` | `route-fit` (Record) |
| R9 | Login and model health | `state/harness/access/login/<provider>/<profile>.json` | JSON | access C1 | `providers.StoreReach` | `pick.LoadHealth`, the try walker | `login-state` |
| R10 | Served listing | `state/harness/preflight/served-<profile>.json` | JSON | access C2 | the listing refresh | `Inventory` | `served-models` |
| R11 | Slots | `state/harness/routing/slots/<SlotID>.json` | JSON, one file per slot | one writer per file, so no interleaving; removal is the release | the claiming process (hook or dispatch) | `slots.Snapshot`, `agents tree` | `schema` 1; `slot` (Record) |
| R12 | Route plan | embedded in `state/harness/dispatch/<DispatchID>.json` (`plan`); stdout of `gateway resolve --format json` | JSON | one record, two outlets | `pick.Plan` → the dispatch process | `agents result`, `--retry`, fit learning | `route-plan` (Wire) |
| R13 | Proxy calls | `state/harness/proxy/calls/<YYYYMMDD>/<proxy>.jsonl`, `<proxy>` = `daemon` or the `ScopeRef` with `:` → `@` | JSONL | append-only; one writer per file; day folders make the sweep a directory removal | that proxy process | the dispatch (folds its calls into `Hop`), the usage ledger fold, `gateway proxy --calls`, the failure watcher | `schema` per line; `proxy-call` (Log) — see D4 |
| R14 | Proxy runtime | `state/harness/proxy.json` | JSON | removed when the daemon exits | the daemon | launchers, doctor | `proxy-runtime` (today `router-runtime`) |
| R15 | Scope record | `state/harness/proxy/scopes/<team>@<id>.json` | JSON | removed when the scoped proxy closes | that proxy | the team route walk | `proxy-scope` |
| R16 | Team defaults | `I/assets/proxy/teams.json` | JSON | built-in | repo commit | `team.Load` | `proxy-teams` |
| R17 | Team overlay | vault `overlay`, key `proxy-teams`; last good copy `state/harness/proxy/teams.last-good.json` | JSON | as R2 | `configure proxy teams` | `team.Load` | `proxy-teams` |
| R18 | Local probe note | `state/harness/routing/local.json` | JSON | last fallback to the local row, for doctor | the dispatch that fell to it | doctor, status line | `route-local` (Cache) |
| R19 | Daemon log | `state/harness/proxy.log` | text | human debugging only once R13 exists | the daemon | people | none (opaque) |

Retired: `state/harness/quota.json` (split into R6, R7, R9), `state/harness/router/route-auto.json` (R7),
`state/harness/agents-inflight/` markers (R11), `I/assets/router/table.json` + `I/assets/catalog/ranks.json` + the
registry `routing` object (R1, R2), `audit.jsonl` action `router_fallback` (R13). Lock files (`proxy.secret`,
`router.spawn`, `router.replace`, `proxy.held`, `proxy.restart-claim`) are unchanged and are not schemas.

## 3. DAG

```mermaid
flowchart TD
  STAGE["Stage / Step (orchestration)"] -->|"Overlay + task"| ASK["RouteAsk"]
  TABLE["RoutingTable (R1 + R2)"] --> PLAN
  CAT["ModelCatalog (R3 + R4)"] --> INV["Inventory (access)"]
  SERVED["Served (R10)"] --> INV
  LOGIN["LoginState (R9)"] --> INV
  LOGIN --> HEALTH["HealthView"]
  QUOTA["QuotaFile (R6)"] --> HEALTH
  ROT["RotationFile (R7)"] --> HEALTH
  SLOTS["Slots (R11)"] --> HEALTH
  FIT["FitFile (R8)"] --> HEALTH
  ASK --> CLS["classify: TierVerdict"]
  CLS --> PLAN{"pick.Plan"}
  INV --> PLAN
  HEALTH --> PLAN
  PLAN -->|"candidates + filters + scores"| RP["RoutePlan (R12)"]
  RP -->|"hops[n]: route.Resolved"| DISP["Dispatch + Hop (orchestration)"]
  DISP -->|"Slot claim"| SLOTS
  DISP -->|"rotation.Stamp"| ROT
  DISP -->|"child request, cct_ token, /d/<dispatch>"| CALL["Call"]
  CALL -->|"asked profile + model"| LAD["TryTarget ladder"]
  HEALTH --> LAD
  LAD --> TRY["Try n"]
  TRY -->|"same wire: relay"| UP["upstream.Caller"]
  TRY -->|"other wire: Codec decode → msg.Request → Codec encode"| UP
  UP -->|"response or ReachError"| TRY
  TRY -->|"hold / reach"| LOGIN
  TRY -->|"rate-limit headers"| QUOTA
  TRY -->|"moved_on"| LAD
  TRY -->|"answered: stream → msg.StreamEvent → client dialect"| CALL
  CALL -->|"JSONL line (R13)"| CALLLOG["proxy calls log"]
  CALLLOG -->|"fold by dispatch"| DISP
  DISP -->|"hop failed: next PlannedHop"| RP
```

| Edge | From → to | Type on the edge | Function today → target |
| --- | --- | --- | --- |
| E1 | Stage → `RouteAsk` | `agentconfig.Overlay`, task text | `RouteReq`, `ModelQuery`, `QueryFor` → `pick.AskOf(stage)` |
| E2 | task → tier | `TierVerdict` | `classifyPromptSignal`, `jev.Ask`, the `fast` backend → `classify.Tier(order, task)` |
| E3 | inputs → plan | `RoutePlan` | `agent.Resolve` + `RouteTable.Pick` + `PlanRoute` + `ResolveRun` → `pick.Plan` |
| E4 | plan → dispatch | `PlannedHop` → `route.Resolved` | `Chain.Dispatches`, `fallbackState.walk` → `agent.Walk(plan.hops)` |
| E5 | dispatch → slot, rotation | `Slot`, `RotationMark` | `inflight.TryClaim`, `PickRotation`, `PickWorkspaceAndStamp` → `slots.Claim`, `rotation.Stamp` |
| E6 | child → proxy | HTTP in the client's dialect, `cct_` token, `/p/<profile>/d/<dispatch>/…` | `Router.route` (`server.go:291`) → `server.Handle` |
| E7 | call → ladder | `[]TryTarget` | `attempts`, `failoverLadderFor`, `confineLadder`, `capLadder` → `ladder.Build(call, table, health, claims)` |
| E8 | try → upstream | bytes, or `msg.Request` through two codecs | `try`, `tryAnthropic`, `tryOpenAI`, `forwardPassthrough` → `ladder.Run` + `dialect.Codec` + `upstream.Caller` |
| E9 | upstream → reach | `ReachError` | `fallbackError`, `authFailure`, `coolDown`, `coolModel`, `markDead`, `noteUnserved`, `condemn` → `upstream.Classify` + `providers.StoreReach` |
| E10 | try → quota | `QuotaEntry` | header scraping in the drivers and `router.Record` → `quota.Record` |
| E11 | call → log → dispatch | `Call` line → `Hop.tries` | `audit.Log(RouterFallback)`, `ranidentity.go` header → R13 + a fold keyed by `DispatchID` |
| E12 | hop failure → next hop | `ErrorKind` | `fallbackState.step`, `overflow`, `runLocal` → `agent.Walk` reading `PlannedHop.after` |

Two ladders, never mixed: the **hop ladder** (`RoutePlan.hops`, walked by the dispatch; may change agent, model and
login) and the **try ladder** (`Call.ladder`, walked by the proxy inside one request; same model, another login
only, bounded by the token's `p`, `f` and `fz` claims).

### 3.1 Worked example

Placeholders: logins `databricks·ws1`, `databricks·ws2`; dispatch `20261204T091500.002-claude`; run `R` =
`run-20261204T081500.000-3fa2c1`; order `2.1`, stage `test`, step `main`, attempt 1.

**1. Stage route request → `RouteAsk`.**

```json
{"agent": "claude", "overlay": {"provider": "databricks", "tier": "standard", "fallback": "agents"},
 "task": "run the gate and fix what fails", "tools": true, "session": "s-7c1e"}
```

**2. `pick.Plan` → `RoutePlan`** (abridged; three of the candidates shown).

```json
{"schema": 1, "at": "2026-12-04T09:15:00Z",
 "basis": {"table_rev": "5d0c1a9e77b2", "inventory_at": "2026-12-04T09:14:58Z", "health_at": "2026-12-04T09:14:59Z"},
 "tier": {"asked": "standard", "alias": "sonnet"},
 "pool": "claude", "ladder": "databricks", "fence": {"profiles": ["ws1", "ws2"]},
 "fallback": {"mode": "agents", "scope": "in_fence", "source": "overlay"},
 "weights": {"price": 0.4, "headroom": 0.4, "latency": 0.2},
 "candidates": [
  {"route": {"agent": "claude", "provider": "databricks", "profile": "ws1", "model": "claude-sonnet-5-5",
             "wire": "anthropic", "runner": "pi", "endpoint": "proxy"},
   "source": "rotation", "quota": "ok", "billing": "credits", "reach": "ok",
   "filters": [{"filter": "login", "pass": true}, {"filter": "held", "pass": true},
               {"filter": "unserved", "pass": true}, {"filter": "fence", "pass": true}],
   "scores": {"price": 1, "headroom": 0.8, "latency": 0.9}, "total": 0.9, "admitted": true, "order": 1},
  {"route": {"agent": "claude", "provider": "databricks", "profile": "ws2", "model": "claude-sonnet-5-5",
             "wire": "anthropic", "runner": "pi", "endpoint": "proxy"},
   "source": "sibling", "quota": "ok", "billing": "credits", "reach": "unverified",
   "filters": [{"filter": "login", "pass": true}, {"filter": "held", "pass": true}],
   "scores": {"price": 1, "headroom": 0.6, "latency": 1}, "total": 0.84, "admitted": true, "order": 2},
  {"route": {"agent": "codex", "provider": "openai", "profile": "acct-a", "model": "gpt-6-1-sol"},
   "source": "rung", "rung": "databricks#1", "quota": "exhausted", "billing": "subscription", "reach": "held",
   "filters": [{"filter": "fence", "pass": false, "detail": "acct-a outside [ws1 ws2]"}], "admitted": false}],
 "hops": [
  {"n": 1, "role": "lead", "candidate": 0, "route": {"agent": "claude", "provider": "databricks", "profile": "ws1",
   "model": "claude-sonnet-5-5", "wire": "anthropic", "runner": "pi", "endpoint": "proxy"}},
  {"n": 2, "role": "sibling", "candidate": 1, "route": {"agent": "claude", "provider": "databricks",
   "profile": "ws2", "model": "claude-sonnet-5-5", "wire": "anthropic", "runner": "pi", "endpoint": "proxy"}}]}
```

`gateway resolve claude --overlay '{"provider":"databricks","tier":"standard","fallback":"agents"}'` prints the same
document, because it calls the same function with the same four inputs; only `at` and `basis` differ in time.

**3. Dispatch starts hop 1.** Writes `state/harness/routing/slots/48211.20261204T091500.002-claude.json`
(`login: "databricks·ws1"`), stamps `rotation.json` `tiers.standard["claude@databricks·ws1/claude-sonnet-5-5"]`,
writes the dispatch record with `plan` and `hops: [{route: <hop 1>}]`. The Pi runner's child gets only a `cct_`
token with claims `p: ["ws1"]`, `f: "databricks"`, `fz: ["ws1","ws2"]`.

**4. The child calls the proxy.** Pi speaks OpenAI chat to `/p/ws1/d/20261204T091500.002-claude/chat/completions`
with model `claude-sonnet-5-5`. The proxy mints `call-20261204T091502.117-a3f09c` and builds the try ladder:

| n | login | wire_model | wire | why | held |
| --- | --- | --- | --- | --- | --- |
| 1 | `databricks·ws1` | `databricks-claude-sonnet-5-5` | `anthropic` | `asked` | false |
| 2 | `databricks·ws2` | `databricks-claude-sonnet-5-5` | `anthropic` | `sibling` | false |

**5. Translation for try 1.** Client wire `openai`, target wire `anthropic`, so mode `translate`:
`openai.DecodeRequest` → `msg.Request{messages: [system, user], tools: [bash, read], max_output: 8192,
stream: true}` → `anthropic.EncodeRequest` → a Messages body. Report: `[{kind: "degraded", path: "max_output",
detail: "clamped 16384 → 8192"}]`. (Today this pair has no translator; the Pi runner is given the wire the row
serves instead. The example shows the target.)

**6. Upstream call, a 429.** `upstream.For("ws1").Do(...)` returns 429 with `Retry-After: 20` and no quota wording.
`upstream.Classify` → `ReachError{Kind: rate_limit, Status: held, Reason: http_429, HTTPStatus: 429,
RetryAfter: 20s, Login: "databricks·ws1"}`. No byte has reached the client. The walker calls
`providers.StoreReach("databricks·ws1", sp, …)`, which writes
`state/harness/access/login/databricks/ws1.json`: `identities.sp.status: "held"`, `reason: "http_429"`,
`held_until: "2026-12-04T09:15:22Z"`. Try 1 outcome `moved_on`.

**7. Try 2 on `ws2`** — same translated body, re-spelled for the login. 200; the Anthropic SSE stream is decoded
to `msg.StreamEvent`s and re-encoded as chat chunks to the client. Rate-limit headers on the reply feed
`quota.Record("databricks·ws2", used_pct: 41, …)`; `StoreReach("databricks·ws2", sp, ok, proof live)`.

**8. The `Call` line** appended to `state/harness/proxy/calls/20261204/daemon.jsonl`:

```json
{"schema": 1, "id": "call-20261204T091502.117-a3f09c", "at": "2026-12-04T09:15:02Z",
 "dispatch": "20261204T091500.002-claude", "token": "9f2c41d07ab3e655", "client": "claude", "kind": "chat",
 "asked": {"profile": "ws1", "model": "claude-sonnet-5-5", "wire": "openai", "stream": true},
 "ladder": [{"login": "databricks·ws1", "model": "claude-sonnet-5-5", "wire": "anthropic", "why": "asked"},
            {"login": "databricks·ws2", "model": "claude-sonnet-5-5", "wire": "anthropic", "why": "sibling"}],
 "tries": [
  {"n": 1, "mode": "translate", "http_status": 429, "outcome": "moved_on", "ms": 310,
   "error": {"kind": "rate_limit", "status": "held", "reason": "http_429", "http_status": 429, "retry_after_ms": 20000},
   "hold": {"scope": "login", "until": "2026-12-04T09:15:22Z"}},
  {"n": 2, "mode": "translate", "http_status": 200, "outcome": "answered", "ms": 8420}],
 "served": "call-20261204T091502.117-a3f09c#t2", "status": 200,
 "losses": [{"kind": "degraded", "path": "max_output", "detail": "clamped 16384 → 8192"}],
 "usage": {"input": 1840, "output": 412, "cache_read": 0, "cache_write": 1790},
 "first_ms": 1010, "ms": 8730}
```

**9. Recorded hops.** When the dispatch ends it folds its calls by `dispatch` id. The plan's hop 1 never failed
from the child's view (the proxy answered), so the dispatch record keeps one `Hop`, and that hop says who served:

```json
"hops": [{"route": {"agent": "claude", "provider": "databricks", "profile": "ws1", "model": "claude-sonnet-5-5",
                    "wire": "anthropic", "runner": "pi", "endpoint": "proxy"},
          "served_by": [{"login": "databricks·ws2", "calls": 14}, {"login": "databricks·ws1", "calls": 0}],
          "tries_moved": 1, "errors": []}]
```

`Envelope.route` is hop 1's route; `ran on` reads `claude → databricks·ws1/claude-sonnet-5-5 (served by
databricks·ws2 after 429)`. `served_by` and `tries_moved` are two fields this area adds to orchestration's `Hop`.

**10. If try 2 had also failed** (say 503), the call ends `final` with status 503; the child's CLI reports the
error; the dispatch's hop 1 gets `errors: [{kind: transient}]`, and `agent.Walk` starts `hops[1]` (`ws2`, which the
`held` filter would now pass or not according to `LoginState`). That is the hop ladder; the try ladder never
changes agent or model.

**Files written in the example:** the slot file (step 3; removed at the dispatch's end), `rotation.json` (3),
`dispatch/<id>.json` (3, 9), `access/login/databricks/ws1.json` (6), `access/login/databricks/ws2.json` (7),
`routing/quota.json` (7), the calls log (8).

## 4. State machines

**Try** (`TryOutcome`; writer: the proxy process serving the call)

| From | To | When |
| --- | --- | --- |
| (planned) | `refused` | gateway-only id, spend cap reached, no credential present |
| (planned) | sending | request written upstream |
| sending | `answered` | first byte relayed to the client |
| sending | `moved_on` | `ErrorKind` in `auth` (after one re-mint), `rate_limit`, `quota`, `transient`; no byte sent; a later target exists |
| sending | `final` | any other kind; or bytes already sent; or the client hung up; or the primary was refused; or no target is left |

**Try ladder** (per call): built once → may grow by one `demotion` (after a quota 429) and one `tpm_spare` (after a
per-minute-token 429 on the last row) → siblings re-ranked at most once (`advanceLadder`, `server.go:397-413`).

**Hop ladder** (per dispatch; writer: the dispatch process): `hops[n]` planned → running → `ok` (stop) or `failed`
→ next hop whose `role` the `fallback.mode` admits and whose `after` matches the error kind → … → `overflow` hop
only after a `quota` failure → `local` hop last, when `LocalRule.stage` is `last`. A `context` failure re-plans
(a bigger window) instead of walking; `canceled`, `usage` and a `policy` refusal stop the walk.

**Hold** (a `Reach: held` row; access §4.1 and §4.2 own the machine): written by the try walker on `rate_limit`
(until Retry-After; default and cap as today) and `quota` (30 min); read as `unverified` after `held_until`; cleared
early by a 2xx on the same login (`clearOnSuccess`, `server.go:358`) or a credential change. Mapped onto breaker
words for the reader who expects them: closed = `ok`, open = `held`, half-open = `unverified` after `held_until`
(the next real request is the probe). No separate breaker object exists or is added.

**Slot**: (none) → claimed (file written under the directory lock, counted against `SlotLimits`) → released (file
removed by its owner at the dispatch's end) | pruned (owner pid gone or start token changed; any reader of the
snapshot may remove it).

**Proxy** (`ProxyStatus`): `starting` (port bound, `proxy.json` not yet written) → `serving` → `draining`
(`/internal/drain-if-idle` on a scoped proxy with no request in flight; refuses new requests) → `stopped` (record
removed). The shared daemon never drains.

**Scope**: opened by its host (`run`: `agents dispatch --waves|--batch`; `detached`: `gateway proxy --serve
--scope`; `ask`: the dispatch) → live while pid and start token match and `/healthz` answers → closed (record
removed) | stale (pid gone; skipped by the route walk with a reason).

**Local admission** (`router/local.go:186-200`, unchanged): waiting → `admitted` | `busy` (the single slot stayed
held past the wait) | `canceled`.

**Stream translation** (per try, in the encoder): idle → message started → block open (text | tool args |
thinking) → block closed → … → message delta (stop reason, usage) → stopped. Text that arrives while a tool block
is open is held and emitted after the tool blocks close (`streamer.late`, `stream.go:52`); a read error before any
output writes nothing, so the try can still move on (`StreamChat`, `stream.go:130`).

**Rotation mark**: picked (stamped when a plan is committed) → deferred n turns (a dear model under `defer_turns`)
→ picked; or `skip_until` set (probe or owner) → expires after 7 days.

**Quota entry**: `unknown` → `ok` | `low` | `exhausted` on each reading; any → `unknown` 15 min after `seen`.

## 5. Human-authored documents

| Document | Where | Format | Why this format |
| --- | --- | --- | --- |
| Routing overlay | vault `overlay/routing`; edited with `claude-code configure routing edit` (opens the document as YAML with the defaults shown as comments, strict-decodes on save, stores JSON) or typed verbs (`configure routing ladder default …`) | stored JSON, edited as YAML | It names the owner's profile and login names, and the repo is public, so it cannot be a tracked file. Stored JSON keeps one loader with `providers` and `capabilities` (access D11). YAML at the editing surface because a person tunes it by hand (ladders, weights, cells) and wants comments and the defaults beside each key |
| Team file | vault `overlay/proxy-teams`; `configure proxy teams edit` | same | same reasons; five keys per team |
| Model additions | vault `overlay/models`; written by `models discover --apply`, `models drop`, `configure models edit` | same | mostly tool-written (discovery), sometimes hand-corrected (limits, wires) |
| Rank and tier defaults | `I/assets/routing/table.json` in the repo | JSON | reviewed in git; no private names |
| A stage's route | `route:` in a skill step or plan task block (orchestration §5) | YAML flat keys | authored beside prose; folds into the `Overlay` |

Considered and not chosen: a Markdown file with frontmatter per ladder or per model (no prose to carry; 64 rank
rows would be 64 files); a tracked `routing.yaml` (would publish account names); TOML (no reader here needs it).

**Routing overlay keys** (every key optional; a key replaces the default at that key, `null` removes it):

| Key | Type | Notes |
| --- | --- | --- |
| `schema` | int | 1 |
| `weights` | `{price, headroom, latency}` floats | all three, sum 1 |
| `cells.<agent>.<alias>` | `{model, effort, login, price {in, cached_in, out}}` | `login` must be a registry login |
| `subs.<sub id>.<alias>` | cell | opencode backends |
| `buckets.<alias>` | list of model ids | Databricks order |
| `ladders.<name>` | list of `{agent, provider, models}` | names `default`, `databricks`; no duplicate rung |
| `pool` | `claude`, `native`, `hybrid`, `databricks`, `auto` | |
| `model_routes.<alias or id>` | list of `{provider, profile}` | profile absent = any |
| `served_aware`, `claude_anywhere` | bool | |
| `classifier` | list of `jev`, `fast`, `local` | `[]` = keywords only |
| `tiers.<tier>` | `{alias, need, min, max, max_cost, only, skip, defer_cost, defer_turns}` | |
| `ranks` | list of `{match, capability, speed, cost, rotate}` | prepended to the defaults; first match wins |
| `local` | `{stage, tiers, lead_every, max_prompt}` | stage `off`, `shadow`, `last` |
| `spend_cap` | `{session_usd, day_usd}` | each in (0, 1000000] |
| `opencode` | `{ladder, work_repo_markers, free_tiers, free_first_output}` | |
| `agent_plans.<agent>` | list of `{id, tier, provider}` | |

**Team file keys**: `schema`; `teams[]` of `{name, kinds[], host, reserved, borrow, fallback[], default}`.
`lifetime` is no longer authored (one value per host).

**Model addition keys** (per `ModelID`): `name`, `family`, `family_name`, `version`, `thinking`, `wires[]`,
`limits {context, output}`, `window_1m`, `spelled {<rule>: <wire id>}`, `efforts {<agent>: [..]}`,
`logins[]` (the logins it was discovered on), `dropped` (bool: hidden from pickers and auto; a hand drop wins),
`note` (free text).

**Who may edit.** Defaults: a repo commit. Overlays: the owner, through `configure` and `vault` verbs; each write
is logged by the existing `audit.Log` (`ModelPin`, `ProviderSwitch` actions). Learned state (R6–R8): only the named
Go writer. A dispatched child has no verb that writes any of them; that is today's situation, not a new rule.

## 6. Old → new mapping

**Types.**

| Old | New |
| --- | --- |
| `providers.Routing`, `router.RouteTable`, `fileTable`, `ranks.json` routing parts | `RoutingTable` |
| `router.Cell`, `providers.RouteCell` | `table.Cell` (`account_key` → `login`) |
| `providers.Rung`, `pickLadder`, `rungGroup` | `Rung`, `RungRef`; ladder state is internal to `pick.Plan` |
| `providers.SpendCap`, `OpencodeRouting`, `Plan` | `SpendCap`, `OpencodeRule`, `AgentPlan` |
| `catalog.Rank`, `rotationRule`, `localRule` | `RankRule`, `TierRule`, `LocalRule` |
| `models.entry`, `TokenLimits`, `spelling` | `ModelSpec`, `Limits`, `Spelling` |
| `catalog.ModelEntry`, `Key`, `State`, `Source` | access `InventoryRow`; `Ready`; `Proof` |
| `router.PickResult`, `Candidate`, `Skip` | `RoutePlan`, `Candidate`, `FilterResult` |
| `agent.Chain`, `agent.Dispatch` (routing fields and flags), `step` | `RoutePlan.hops`, `PlannedHop`, `HopRole` |
| `agent.RoutePlan`, `PlanHop`, `Workspace`, `Runner`, `RunnerKind`, `Tier`, `LocalHop` | `RoutePlan`, `PlannedHop`, `route.Runner`, `TierVerdict` |
| `agent.ModelRoute`, `ModelQuery`, `RouteReq`, `router.PickOpts`, `PinSpec` | `RoutePlan` (output), `RouteAsk` (input) |
| `router.Policy`, `PolicyKind` | `FallbackPolicy`, `FallbackScope` |
| `agent.TierSlot`, `PoolMember`, `router.RoleCell`, `RotatedLead` | `Candidate` with `source: rotation`; `RotationMark` |
| `router.Entry` | `QuotaEntry` + `RotationMark` + access `LoginState` |
| `router.Verdict`, `VerdictKey` | access `IdentityState`, `RouteState` |
| `armPicks` | `RotationFile` |
| `inflight.Claim`, `Leaf`, `Snapshot`, `Limits` | `Slot`, `SlotSnapshot`, `SlotLimits` |
| `attemptLadder`, `providers.Target` (as a ladder row), `passthroughHop`, `passthroughTPM`, `tpmSpareSlot` | `[]TryTarget`, `Try` |
| `fallbackError`, `prevStatus`, `retry.Error` (classification fields), `gatewayRefusal` | `ReachError` with `Kind` |
| `reqMeta`, `callKind` | `Call`, `CallKind` |
| `translate.block`, `messagesRequest`, `chatRequest`, … | `msg.*` + the `anthropic` and `openai` codec structs |
| `translate.WebSearch`, `Advisor`, `Call`, `Reply`, `ToolResult`, `Answer`, `searchJob` | `msg.ServerSpec`, `msg.Block` (`tool_call`, `server_result`), `ToolRound` |
| `proxy.State`, `proxyteam.Kind`, `Facts` | `ProxyState`, `WorkKind` (computed from `Trace`) |
| `models.Type` incl. `coworker` | removed; a row's label comes from `route.Resolved` |

**Enum and id spellings.**

| Old | New |
| --- | --- |
| account key `provider·profile` | `LoginID` |
| `opencode·<sub>` account keys | `LoginID` of the registry row behind the sub (the sub id stays a `subs` key) |
| `github·unpinned` | no value: the `account` filter fails with `detail: no pinned GitHub account` |
| `advisor:<source>` account | the advisor's own login row |
| tier slot key `profile/model` | `RouteID` |
| `modelRoutes` `"provider:profile"`, `"provider:auto"` | `{provider, profile}`, profile absent |
| gates `row`, `available`, `account`, `exhausted`, `free`, `off`, `auth` | `FilterID` same words; `auth` → `login` |
| account state `ok`, `low`, `exhausted`, `unknown` | `QuotaLevel`, same values |
| policy kind `none`, `same-workspace`, `any-in-fence` | `FallbackScope` `planned`, `same_login`, `in_fence` |
| runner kind `own` | `Runner` `cli` |
| runner `auto` | request value only; never in a `RoutePlan` hop |
| `ModelRoute.Source` `prefix`, `type`, `flag`, `account`, `pool`, `session`, `pin`, `default`, `own-login` | `CandidateSource` `request` (flag, type, account), `pin`, `rotation` (pool), `cell` (default), `request` + `Exposure: own_login`; `prefix` is a `Miss{kind: prefixed}`; `session` is the request's own profile |
| `ModelRoute.Dialect` `own-login` | `wire` is the agent's own; `Exposure: own_login` |
| `ModelRoute.Served` `no`, `unverified` | `Reach` `unserved`, `unverified` |
| catalog state `ready`, `not_ready`, `unlisted`, `unknown` | `Ready` `ready`, `not_ready`; `Reach: unserved` / `not_listed`; `Ready: unknown` |
| catalog source `served-cache`, `snapshot`, `live`, `own-login`, `static` | `Proof` `listing`, `listing`, `live`, `local`, `none` |
| `LocalDown` eight phrases | `Reason` `transport` (refused, timeout, unreachable), `http_5xx` (bad status), `not_ready` (no model loaded, bad response), `not_listed` (no last-resort row); `ErrorKind: canceled` |
| `LocalOutcome` `admitted`, `busy`, `cancelled` | same, spelled `canceled` |
| local stage `off`, `shadow`, `last` | `LocalStage`, same |
| provider mode `rotate`, `exclusive` | unchanged (`ProviderMode`) |
| team kind `group`; host and lifetime `phase` | `WorkKind group`; `TeamHost run`, `Lifetime run` |
| scope `<team>@<id>` (file) and `<team>:<id>` (endpoint) | `ScopeRef` `<team>:<id>`; the file stem is derived |
| call kinds | `CallKind`, same values |
| `fallbackError.hard` | `ErrorKind: quota`, `Reason: quota` |
| `fallbackError.auth` | `ErrorKind: auth` |
| retry kinds `auth rejected`, `rate limited`, `transient failure`, `failed`, `quota exhausted`, `context overflow` | `ErrorKind` `auth`, `rate_limit`, `transient`, `fatal`, `quota`, `context` |
| `retry.Error` flags `ProxyRefused`, `ProxyDown`, `PolicyRefusal`, `Cancelled`, `ShouldRetry` | `Reason: proxy_down`; `FailKind: policy`; `ErrorKind: canceled`; `Reason: should_not_retry` |
| jev classes `off`, `training`, `timeout`, `bad response`, `down` | `ClassifierTry.outcome`, `bad_response` |
| keyword verdict `neutral`, `low`, `high` | `Tier` absent, `fast`, `deep` |
| `responses_only`, `chat_only` | `ModelSpec.wires` |
| `model_alias` holding `astra` | `ModelCatalog.words` |
| restart status `would restart`, `would stop` (with spaces) | `would_restart`, `would_stop` |

**Files.** See the "Retired" paragraph under §2.

## 7. Target package layout (fresh tree)

| Package | Holds | May import |
| --- | --- | --- |
| `route` | every id and small enum of §1.1; `Route`, `Target`, `Resolved`, `Fence`, `Wire`, `Runner` | stdlib |
| `routing/agentid` | per-agent facts: `RouteFacts`, `EffortRule`, binary names | `route` |
| `routing/models` | `ModelCatalog`, `ModelSpec`, `Spelling`, `Spell`, `Resolve`, family rules | `route`, `platform/schemas`, assets |
| `routing/table` | `RoutingTable` and sub-types, `Load`, validation | `route`, `routing/models`, `platform/schemas`, assets |
| `routing/quota` | `QuotaFile`, `QuotaEntry`, `RotationFile`, `RotationMark`, `FitFile`; their single writers | `route`, `platform/{schemas,paths}` |
| `routing/slots` | `Slot`, `SlotLimits`, `Claim`, `Snapshot` | `route`, `platform/{schemas,paths,proc}` |
| `routing/classify` | `TierVerdict`, the backends behind one `Backend` interface (`jev`, `fast`, `local`, `keywords`) | `route`, `routing/table`; the `jev` client package |
| `routing/pick` | `RouteAsk`, `HealthView`, `RoutePlan`, `Candidate`, `FilterResult`, `PlannedHop`; `Plan` (pure); `LoadHealth` (the only I/O, in its own file) | `route`, `routing/{models,table,quota,slots,classify}`, access's `providers` (for `LoginState`, `Inventory`) |
| `platform/loss` | `Loss`, `LossKind`, `Report` | stdlib |
| `proxy/msg` | the neutral message model of §1.6 | stdlib |
| `proxy/dialect` | `Codec`, the registry `For(route.Wire)` | `proxy/msg`, `route`, `platform/loss` |
| `proxy/dialect/{anthropic,openai,responses,gemini}` | one codec each with its wire structs | `proxy/msg`, `proxy/dialect`, `routing/models` (limits, spelling) |
| `proxy/upstream` | `Caller`, optional interfaces, `Classify`, the per-surface callers | `route`, access's `providers` (credentials, `ReachError`, `StoreReach`), `remote/egress` |
| `proxy/tools` | the server-side tool loop: search, advisor, `ToolRound` | `proxy/msg`, `remote/websearch` |
| `proxy/ladder` | `Call`, `Try`, `TryTarget`, `Build`, `Run`, the calls-log writer | `proxy/{msg,dialect,upstream,tools}`, `routing/{table,quota}`, `route` |
| `proxy/team` | `Team`, enums, `Load`, `TeamFor` | `route`, `platform/schemas` |
| `proxy/session` | session and client tokens (access T23, T24) | `route`, vault |
| `proxy/server` | HTTP listener, path routing, auth of the client, drain, health | everything under `proxy/`, `routing/table` |
| `proxy` (root) | `ProxyState`, `Scope`, daemon start and stop, the client side of `/internal/*` | `route`, `proxy/team`, `platform/*` |

Import rule in one line: `route` ← `routing/*` ← `proxy/*`; `proxy/msg` and `platform/loss` import nothing of
ours; nothing under `routing/` or `proxy/` imports `agent`. Today `proxy/server` imports `agent` and `dev/worktree`
(`server/retry.go:15-16`) for the opencode failure retry; in the target that endpoint posts a `Failure` and the
dispatcher re-sends (it is an orchestration action, not a proxy one).

## 8. Open decisions

- [ ] **D1 — One table document, or keep three sources.**
  a) one `RoutingTable` (R1 + R2); b) keep `table.json`, the registry `routing` object and `ranks.json`.
  Today: 3 sources, 2 packages that each hold part of the truth (`router`, `catalog`), and `providers.Routing`
  re-declared as `RouteTable` fields at load (`table.go:137-158`).
  Recommended: a — `gateway resolve` then has one `table_rev` to print. Blocks: §1.2, R1, R2. Answer: —
- [ ] **D2 — The routing overlay's home.**
  a) its own vault key `overlay/routing`; b) stay nested under `overlay/providers.routing`; c) a file under
  `state/harness/`.
  Today: b. A provider row edit and a ladder edit rewrite the same document.
  Recommended: a — separate writers, separate validation; c would make it the only owner-authored config outside
  the vault. Needs one vault migration step. Blocks: R2. Answer: —
- [ ] **D3 — Where agent-independent model health lives.**
  Access keys observed route rows by `RouteID`, which carries an agent. A model-level 429, a quota denial, an
  unserved or not-ready endpoint is true for every agent on that login (today keyed by model alone:
  `Entry.Unserved`, `ModelDead`, per-model `Cooling`, `state.go:73-78`).
  a) add `models map[ModelID]RouteState` to `LoginState` for those, keep `routes[RouteID]` for agent-specific facts
  (the tools probe, the wire); b) write one `routes` row per agent on each event (5 writes, and an agent added later
  misses the hold); c) leave as designed and accept that a hold learned through codex is not seen by claude.
  Recommended: a. Blocks: R9, the `held` and `unserved` filters. Answer: —
- [ ] **D4 — The proxy call record.**
  a) a JSONL line per client request (R13), one file per proxy per day; b) put `tries` on the usage ledger's row
  (one log, owned by the usage catalog); c) keep today's audit entry per failover and the text log.
  Today: c. A dispatch cannot tell that another login served it except from a response header.
  Volume: one line per request; a long session makes several hundred calls. Not measured.
  Recommended: b if the usage catalog's row can hold a nested `tries` array, else a. Both give the dispatch the
  `served_by` fold; a second per-request log beside the ledger doubles the writes. Blocks: R13, E11. Answer: —
- [ ] **D5 — How many codecs to build.**
  a) `anthropic` and `openai` (the pair that exists), with `responses` and `gemini` relayed only; b) all four, so an
  Anthropic-dialect client can reach a Responses-only model (today a 400, `server.go:647-650`) and Pi can reach any
  wire; c) four codecs built on vendor SDK types (`anthropic-sdk-go`, `openai-go`, `google.golang.org/genai`: three
  new module trees).
  Recommended: a first, with the `Codec` interface fixed so b is additive; hand-written structs that decode only
  the fields read and keep the rest in `extras`, because the proxy must pass unknown fields through and SDK structs
  drop them. Blocks: §1.6. Answer: —
- [ ] **D6 — Sibling order: rendezvous hashing by session.**
  Today: `WorkspaceQuery.StickyKey` already "prefers one deterministic healthy sibling for prefix-cache locality"
  (`arm.go:52`); the tie-break otherwise is least load, then least recently picked (`route-auto.json`).
  a) order equally healthy sibling logins by rendezvous hash of (`RouteAsk.session`, `LoginID`) in both ladders,
  keeping LRU only for untyped tier rotation (where spreading quota is the purpose); b) keep LRU everywhere.
  Effect of a: the same session keeps hitting the same login, so its prompt cache stays warm; `RotationFile.logins`
  and `pending` are then read only for load. Cache-hit rate before and after is not measured (R22 needs it).
  Recommended: a, after one before/after reading of `cache_read` share from the ledger. Blocks: nothing. Answer: —
- [ ] **D7 — Breaker.**
  a) no breaker object: `held` rows with `held_until` from Retry-After, read by filters and by the try ladder
  (this draft; access made the same call); b) a per-login breaker with failure counts and a half-open probe.
  b adds a threshold and a wait that do not exist (R40).
  Recommended: a. Blocks: nothing. Answer: —
- [ ] **D8 — `PolicySameWorkspace` / `same_login`.**
  Declared, and no fallback mode produces it (`policy.go:19,86-98`). a) keep the value for a future mode; b) drop
  it, leaving `planned` and `in_fence`.
  Recommended: b. Blocks: `FallbackScope`. Answer: —
- [ ] **D9 — Storage for quota, rotation and slots.**
  a) JSON files as in §2; b) one sqlite database for routing state.
  Reads are whole-file (≤ about 10 logins) or a directory listing; the only aggregate (latency p50/p95) is a fold of
  the usage ledger, which the usage catalog owns.
  Recommended: a. Blocks: R6, R7, R11. Answer: —
- [ ] **D10 — Reporting translation losses to the client.**
  a) the `Call` record only; b) also a response header listing `<kind>:<path>`; c) fail on any loss.
  c is a new refusal. b costs one header per translated response.
  Recommended: b. Blocks: §1.6. Answer: —
- [ ] **D11 — Things in this area that are limits today, listed so none is added or removed by accident.**
  Spend cap (off unless set); slot limits (24 per login, 4 per CPU machine-wide); batch per-key 4; local row single
  slot; search 10 rounds and 5 results; SSE line 32 MiB; Retry-After default and cap; quota-dead 30 min; listing TTL
  24 h; quota reading stale after 15 min. The catalog carries each at today's value. Changing any is a separate
  owner decision. Answer: —
- [ ] **D12 — The opencode failure-retry endpoint inside the proxy.**
  Today `/internal/opencode/retry` loads a dispatch record and re-launches it from the proxy process
  (`server/retry.go:28-75`), which is why `proxy/server` imports `agent` and `dev/worktree`.
  a) move the re-send to the dispatcher (the proxy only files the `Failure`); b) keep it.
  Recommended: a — it removes the one upward import in §7. Blocks: the import rule. Answer: —

## 1.9 Additions after checking the Astra draft

Each row was missing or wrong in sections 0–8 above and was verified in the code before it was added. Where a row
changes an earlier statement, this section wins.

| Addition | Evidence | Type consequence |
| --- | --- | --- |
| The table has a `pi` column, and `fable` is not a routed alias | `RouteAgents` ends in `agentid.Pi`; `RouteAliases` = opus, sonnet, haiku, "fable stays Claude Code's own alias" (`I/routing/providers/providers.go:194-198`); `table.json` rows each carry a `pi` cell | `cells` is keyed by `AgentID` only, so the `pi` column is dropped: a Pi-run hop takes the asked agent's cell and `runner: pi`. `Alias` keeps four values, and `RoutingTable.routed []Alias` says which of them have cells (three today). `model_routes` and `cells` validate against `routed`, as now |
| The proxy refuses a Fable id on a Databricks serving row and names that profile's Opus id | `fableRefusal` (`I/proxy/server/rewrite.go:116-127`) | an existing refusal: `Try.outcome: refused`, `Reason: not_listed`, with the Opus id in `detail`. Carried at today's behaviour; widening it is the owner's call (D13) |
| Some billing keys have no registry row | `ownConnectorRoute`: "no registry row, the plan id as its account" (`I/agent/route.go:207-209`); `opencode·go`, `opencode·nvidia`, … in `table.json` billing | **`BillingRef`** `{kind BillingRefKind, login LoginID, agent AgentID, connector Connector, advisor AdvisorSource}`; `BillingRefKind`: `login` (a registry row), `connector` (an agent's own backend plan: needs `agent` + `connector`), `advisor` (the advisor's own source). `RoutingTable.billing`, `Cell.login`, `QuotaFile.logins`, `SlotLimits.per_login`, `Slot.login` are keyed by `BillingRef`, not `LoginID`. A `connector` hop cannot fill `route.Resolved.provider`/`profile`; it is recorded with `Exposure: own_login` and the connector named (D14) |
| `Connector` | `RouteOpencodeSubIDs`; `table.json` `opencode_sub` keys | enum `zen-free`, `opencode-go`, `github-copilot`, `openai`, `nvidia`; `RoutingTable.subs` is `map[Connector]…`; `Rung.models` for an opencode rung becomes `connectors []Connector` (today one array holds both) |
| A model selector is four things under one string | plain id, Claude alias, GPT family word, `auto` (`rules/providers.md` → Model selection: "GPT aliases choose highest READY version") | **`ModelSelector`** `{kind SelectorKind, model ModelID, alias Alias, family string}`; `SelectorKind`: `model`, `alias`, `family` (the newest ready member of a family word such as `sol`, `terra`, `luna`, `astra`), `auto` (rotation picks). Used by `Cell.model`, `Rung.models`, `buckets`, `model_routes` keys and `RouteAsk`. It replaces `ModelCatalog.words` |
| Context and output limits have two precedence rules | `LimitsFor`: catalog context, then listed; listed output beats catalog (`I/routing/providers/resolve.go:196-204`). `ContextTokens`: listed, then catalog window, 1M rules, then the `CLAUDE_CODE_DISABLE_1M_CONTEXT` env cap (`providers/preset.go:392-406`) | **`EffectiveLimits`** on each `Candidate`: `context`, `output int`; `context_from`, `output_from LimitSource` — `listing`, `catalog`, `request` (a typed `[1m]`), `row` (the profile's cap), `env` (the legacy env cap). `route.Resolved.window` is `EffectiveLimits.context`; the source is no longer lost (D15) |
| A token's scope and the fence are not the same set | a per-minute-token rescue "may take one sibling outside its scope" when no closed fence exists (`I/proxy/server/quota.go:206`); the local hop's row is added to a non-empty inherited fence (`RoutePlan.admitLocal`, `I/agent/localhop.go:51-57`) | `TryTarget.exception ScopeException` and `PlannedHop.exception`: `tpm_unfenced_sibling`, `local_row_admitted`; absent on every other row. Both exist today; the field only makes them visible |
| A resend inside one try target is a real upstream send | re-mint after a 401 (`sendWithAuth`); one resend without `reasoning_effort` on a 400 (`retryWithoutEffort`, `I/proxy/server/effort.go:117`) | `TryWhy` gains `auth_replay` and `param_repair`; each is its own `Try` row, so `tries` counts every send |
| Server-side search details | backend `I/remote/websearch` (Tavily); the synthetic Anthropic result carries the snippet under `encrypted_content` (`I/proxy/translate/websearch.go:220`) | the neutral `server_result` holds `hits []{title, url, snippet}`; only the `anthropic` codec writes `encrypted_content`. The search tool is the access catalog's `mcp:web_search` capability bound to the proxy as executor: **`ToolBinding`** `{capability CapabilityID, wire_name string, executor ToolExecutor}`, `ToolExecutor`: `client`, `proxy`, `vendor` |
| Team kind is picked in a fixed order | `KindOf`: interactive, group, memory, carried, nested, lane, else single (`I/proxy/proxyteam/proxyteam.go:130-146`) | `WorkKind` derivation from `Trace` keeps that order |
| Catalog discovery and sync records | `DiscoverResult`, `DropResult`, `SyncOptions`, `SyncPlan`, `menuChange` (`I/routing/catalog/picker.go:58,200`, `menu.go:308,433-439`) | **`Discovery`** `{login LoginID, proof Proof, status DiscoveryStatus, additions []ServedModel, exclusions []Exclusion}`; `DiscoveryStatus`: `preview`, `applied`, `skipped`, `failed`. **`Exclusion`** `{model ModelID, why ExclusionWhy, at time.Time}`; `ExclusionWhy`: `manual` (a hand drop; wins), `deprecated`, `gateway_only`. Stored in R4 as `dropped` plus `why` |
| Jev job records | `Job`, `StartOpts`, `PassState`, `Status`, `remembered` (`I/routing/jev/job.go:50-75,882`), `backoffState` (`jev.go:269`), `passReport` (`serve.go:95`) | training is a background job, not routing: **`TrainingJob`** and **`TrainingPass`** keep today's fields with `status` from the memory catalog's job status vocabulary; carrier `state/harness/jev/job.json` gains `schema`. `ClassifierBackoff` `{classifier ClassifierID, until time.Time, slow int}` replaces the `jev-backoff` text marker |
| The proxy call record must not hold content | — (design rule) | `Call`, `Try` and `ToolRound` hold ids, names, counts, statuses and times only: no prompt, output, header value, tool argument or upstream error body. `ToolRound.query` is removed |
| A tool-loop round is a new upstream request, not a retry | `searchLoop` (`I/proxy/server/websearch.go:80-102`) | `Call.parent CallID` opt: each follow-up round is a child `Call`, so `tries` never mixes a 429 replay with a tool continuation |
| `quota.json` cannot be rewritten in place while the old tree runs | "a running old daemon reads it" (`router/state.go:649-651`) | already met by R6's new path; added to Risks: the old file is read once for import and never written by the new tree |
| Spend-cap day is the local day | "per session and per local day" (`I/routing/providers/routing.go:132`) | `SpendCap.day_usd` keeps the local-day boundary; RFC3339 UTC timestamps on records do not move it |

Three more decisions follow from these rows:

- [ ] **D13 — Fable on Databricks serving, and `frontier` in the classifier.**
  Today: the proxy refuses a Fable id on a Databricks serving row; `fable` has a Databricks bucket in `table.json`
  yet is not a routed alias; the Jev question has no `frontier` choice, so only a typed tier reaches it.
  a) carry all three as they are and have `table.Load` report the mismatch as a note; b) make `fable` a routed alias
  and drop the refusal; c) add `frontier` to the classifier question.
  Recommended: a now. b removes a refusal (allowed under R40) but needs evidence that a workspace serves Fable;
  c changes what untyped tasks cost. Blocks: `RoutingTable.routed`. Answer: —
- [ ] **D14 — Own-plan connectors with no registry row.**
  a) keep `BillingRef{kind: connector}` and accept hops whose `Resolved` has no provider or profile; b) give each
  supported connector a registry row (provider `opencode` would be a seventh `ProviderID`); c) rows under the
  provider that bills them (`github`, `openai`), leaving `zen-free`, `opencode-go` and `nvidia` as connectors.
  Recommended: a for the port; c afterwards for the two that map onto existing providers. Blocks: `Cell.login`,
  `QuotaFile` keys. Answer: —
- [ ] **D15 — One limits rule.**
  a) record both observations and the source on every candidate, behaviour unchanged; b) also unify the two
  precedence rules (listed beats catalog for both numbers).
  Recommended: a; b can raise or lower a launched window and needs a before/after list of affected models.
  Blocks: `EffectiveLimits`. Answer: —

## Differences from the Astra draft

The job `20261204T083712.832-codex` finished (`done`, 17m52s) and wrote
`memory/reports/2026-12-04-research-20261204T083712.832-codex.md` (1,132 lines). Read: its recommendation and
corrections (lines 21–51), target types §1.1–§1.5 and §1.7–§1.8 (420–609, 698–770), and its decisions (1099–1132).
Not read: its inventory tables (52–419), wire DTO section (610–697), carriers, DAG, state machines, documents and
mapping (771–1098). Nine of its ten inventory corrections were checked in the code and hold; they are folded into
§1.9. The tenth (what `hopOf` records, `I/agent/fallback.go:380-409`) was not read; this document reaches the same
conclusion from `server.go:457-470`.

Folded in: the rows of §1.9 (the `pi` column and `fable`, the Fable refusal, `BillingRef`, `Connector`,
`ModelSelector`, limit sources, scope exceptions, replay tries, the search backend and `encrypted_content`, the
capability binding, discovery and exclusion records, Jev job records, content-free call records, child calls for
tool rounds, the old `quota.json` rule, the local-day spend cap), the `advisor` call kind, and D13–D15.

Disagreements:

| Topic | Astra draft | This document | Reasoning |
| --- | --- | --- | --- |
| Decision record | `router.Decision` wrapping orchestration's `RoutePlan`, plus `Selection`, `ScoredOption`, `Skip` | one `RoutePlan` holding candidates, filters, scores and hops | two records can drift, which is today's defect (`PickResult` vs the "shadow" plan). Orchestration left `RoutePlan`'s fields to this area. Its point that a dropped option should reference an `InventoryRow` instead of a half-filled `Resolved` is fair: a dropped `Candidate` may carry `row RouteID` in place of `route` |
| Ids | random `rd-<32hex>`, `rq-<32hex>`, `cl-<32hex>`; path ids `<TableID>/cells/<key>`, `<LadderID>/<key>`; `TableID`, `CatalogID`, `RankID`, `SavedID` | `CallID` `call-<stamp>-<6hex>`, `TryRef`, `RungRef` `<ladder>#<n>`, `CellKey`; no id for the plan (it lives in its dispatch record) or for the one table and one catalog | the stamp form matches `DispatchID` and `RunID` and sorts by time; one table and one catalog exist, so a root id for each names nothing. Its `RungID` with an authored key survives a reorder, which `#<n>` does not: adopt an optional `key` on `Rung` if ladders get edited often |
| Message-level ids | `llm.TurnID`, `BlockID`, `CallID`, `NativeID` on every message, block and tool call | none; a block is addressed by its index inside one request, the vendor's tool-call id is kept as `call.id` | nothing persists a message (its own rule: no prompts or output in records), so the ids would have no reader |
| Attempt record | `Attempt` embedding a whole `orch.Hop`, plus `AttemptEvent` snapshots (`started`, `observed`, `finished`), `CallResult`, `RetryObservation`, `RetryPolicy` | one `Call` line with `tries[]`, written at the end | three lines per send with a full snapshot each multiplies the log for a fact one line holds. Cost of this choice: a proxy killed mid-call leaves no line. If that matters, write a `started` line too (same schema, `tries` empty) |
| Try status | `orch.DispatchStatus` on an attempt | `TryOutcome` (`answered`, `moved_on`, `refused`, `final`) | a try is not a dispatch: `moved_on` and `refused` have no `DispatchStatus` value, and `lost` or `canceled` mean something else there |
| Outer causes on an attempt | `AttemptCause` includes `runner_fallback`, `agent_fallback`, `local_fallback` | `TryWhy` has proxy-level values only; those three are `HopRole`s on `PlannedHop` | the proxy never changes agent or runner; putting dispatch-level causes on a proxy record mixes the two ladders it otherwise keeps apart |
| Local stage | `LocalStage`: `off`, `last` | `off`, `shadow`, `last` | `localStages` has three values (`I/routing/catalog/rank.go:60`) |
| Weights | a struct with three fields, "no arbitrary dimension registry" | `map[Dimension]float64` over a closed `Dimension` enum | the code names dimensions through an interface and says more can be added beside them (`router/pick.go:112-119`); the map with a closed key type gives the same check |
| Table and catalog shape | lists of objects that each repeat their parent id (`Cell{ID, Table, …}`) | maps keyed by typed ids | the overlay rule is replace-by-key; a keyed map is that rule, a list needs a merge key and a duplicate check |
| Rotation rule references | `Only`, `Skip` hold `RankID`s | hold rank patterns | a rank row has no authored name today; adding one to 64 rows is work with no reader until rules are edited by hand |
| Fallback record | `Fallback{Mode, Domain, Source, Agents, OffArm}` | `FallbackPolicy{mode, scope, source}` | `Agents` and `OffArm` are functions of `mode` (`PolicyOf`, `router/policy.go:86-98`); storing them lets a record contradict itself |
| Capacity records | `inflight.Claim` with `State` `active`, `released`, `expired` | `Slot`, a file that exists while held | a released slot is a removed file; a stored `released` state needs a sweeper and a reader that filters, and orchestration already uses `Claim` for file and order claims |
| Quota key | `BillingRef` everywhere, lists of accounts | adopted (§1.9), as map keys through its string form `login:<LoginID>`, `connector:<agent>/<connector>`, `advisor:<source>` | same content; a keyed map keeps one writer per key simple |
| Human documents | separate routing, model, classifier and team documents | routing overlay, team file, model additions; the classifier question stays a built-in asset | nobody tunes the question by hand today; an overlay for it can be added by the same rule later |
| Team host `phase` | kept | renamed `run` | orchestration gave "phase" one meaning; the host is the run's owning process |
| Sibling conflicts | listed as its D1 for the owner | picked in the Context table with reasons | the brief asked for a pick; both drafts land on the same three (`route.Runner`, access's `Wire`, separate status kinds) |

## Phases

No runnable surface: this document is a schema design. Phase 0 (baseline capture: `claude-code gateway resolve
<agent> --format json` per agent, `claude-code gateway proxy --format json`, one translated request and its
`proxy.log` lines) and the implementation phases are written after approval stop 1.

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/routing/... ./internal/proxy/...
```

## Risks

| Risk | Catcher |
| --- | --- |
| `pick.Plan` as a pure function changes a pick that today depends on call order (a refresh inside `Pick`, `refreshStale`, `pick.go:133`) | Phase 0 captures `gateway resolve` JSON per agent; the new function's `hops` must equal it for the same inputs. Negative control: with one login marked `held`, the old and new output must both drop it |
| Folding four records into `RoutePlan` loses a private pick flag (`keepCaller`, `fixedModel`, `servedRepick`) | each flag is listed in §0.2; the port maps every one to a `HopRole`, a `CandidateSource` or a note before `agent.Dispatch` is deleted |
| The neutral model drops a field a same-dialect relay carries today | a same-wire call never decodes (mode `relay`); control: byte-compare a relayed request before and after |
| Rate-limit and quota wording is matched by text (`providers.IsQuota`, `quota.go:165`) and a vendor changes it | `Classify` keeps the status-only fallback (`rate_limit`); the `Call` log shows a rise in `rate_limit` with no `quota` |
| Moving health out of `quota.json` while an old daemon still reads it | one release reads both (access §2); `gateway proxy --restart --if-changed` is already the upgrade step |
| `served_by` on a hop is wrong when one dispatch's calls are split across proxies (a scoped proxy and the daemon) | the fold reads every `calls/<day>/*.jsonl` for the dispatch id; control: a dispatch routed through a scoped proxy shows its calls |
| Unverified here | `proxy-tokens/` and `jev/job.json` shapes; whether every vendor's rate-limit headers feed `router.Record`; the `fast` classifier backend's code path; the Responses and Gemini wire field lists in §1.6 are from the vendors' public APIs, not from code in this repo |

## Tasks

None until approval stop 1.

## 9. Missing details and layering fixes (audit 2026-12-04)

- **Fixing the `proxy` ↔ `driver/opencode` layer inversion (codegraph #2 co-change pair, weight 19):** in the old
  repo, `internal/proxy/server` hosts the warm `opencode serve` pool (`lease.go`) and `/internal/opencode/retry`
  imports `agent` and `worktree`. Under [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md),
  `proxy` sits at rank 5 and `driver/opencode` at rank 7 — `proxy` cannot import `driver/opencode`. In the rebuild,
  the warm `opencode` server pool lives in `internal/driver/opencode` (rank 7), either hosted as its own daemon
  (`ServerKind: opencode`) or registered into the shared daemon through a narrow `core/servers.LeaseManager` interface
  injected from `ops`/`cli`. `proxy` remains purely an HTTP model router + `mask.sock` host.
- **Streaming disconnect, prompt-cache preservation and thinking deltas:**
  - Client EOF or context cancellation mid-stream immediately cancels the upstream request, flushes a `partial` usage
    row, and marks the `Try` `final` (never retries the next target after bytes were sent or client disconnected).
  - Same-dialect relay (`mode: relay`) passes Anthropic `cache_control`, beta headers and extended-thinking blocks
    byte-for-byte; translated calls (`mode: translate`) explicitly record dropped `cache_control` / `thinking` fields
    in `Call.losses` (D10).
- **Daemon lifecycle, `/healthz` readiness and `mask.sock`:**
  - `proxy.Ensure` verifies both PID/start-token liveness AND `/healthz` 200 before returning, with a bounded poll
    (eliminating the 3 s startup race that forced a Pi fallback to CLI).
  - Binary upgrade uses `exehash` comparison: `gateway proxy --restart --if-changed` drains only idle scoped proxies
    and hands off the shared daemon cleanly; active streams finish before exit.
  - `mask.sock` (`ServerKind: mask`, 0600 unix socket + peer-uid check) stays owned by the proxy daemon so secret
    redaction in hooks (`secrets-out`) never needs to open `vault.db` directly.
