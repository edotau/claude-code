---
scope: harness
---

# Providers Reference: Profiles, Models and Routing

The registry, catalog facts, inventory, cooldowns, pools and the planner's steps. What an agent needs day to day is
the rule: [rules/agents-providers.md](../../rules/agents-providers.md).

How a model request becomes an ordered list of routes. Credentials, exposure labels and the proxy:
`rules/credentials-proxy.md`. Design: `plans/claude-code/archive/2026-12-04-schema-proxy-router.md` and
`plans/claude-code/archive/2026-12-04-schema-access.md`.

## Registry (`internal/provider/registry`)

- **Rows:** one `ProviderSpec` per provider (`anthropic`, `databricks`, `github`, `google`, `magnitude`, `openai`);
  each holds `ProfileSpec` accounts keyed by profile id. A provider with no profile rows acts as its own profile.
- **Overlay:** the vault overlay `providers` (`claude-code vault overlay --set providers '<json>'`) replaces a default
  row by provider id and merges profiles by id; set `disabled: true` to drop a default profile. Profiles inherit the
  provider's `base_url`, `auth` and `billing` when theirs are empty.
- **Secret fields hold vault names, never values.** Default name: `<PROVIDER>[_<PROFILE>]_<SUFFIX>` (`SecretName`).
- **Audience:** a profile's `agents` and `runners` lists (`ProfileSpec.Takes`) name who is routed to it unasked; an
  empty list means any. A request that names the profile (`--profile`) reaches it for every agent and runner.
- **Databricks workspaces:** three workspace profiles (`dev`, `qa`, `prod`) under provider `databricks`, with zero
  mirrored `gw-*` profiles (`ProfileSpec.Principals` expands each workspace into `(workspace, m2m)` priority 0 and
  `(workspace, oauth)` priority 1 across `serving` and `gateway` surfaces). `claude-code databricks import [--apply]`
  groups `~/.databrickscfg` sections by normalized `host`, keeps `workspace_host` and `m2m.client_id` plain in the
  `providers` overlay, and seals only actual secrets (`@secret:DATABRICKS_<ID>_M2M`, `@secret:DATABRICKS_<ID>_OAUTH`).
  `--provider ai-gateway` and `--pool ai-gateway` remain routing selectors mapping onto `provider=databricks` +
  `surface=gateway` (`/p/<profile>/g` on the loopback proxy).
- **Anthropic profiles:** `ultra` is the Claude CLI's subscription sign-in (`auth: cli`, `billing: subscription`,
  `agents: [claude]`, `runners: [cli]`); `api` is the Messages API key (`ANTHROPIC_API_KEY`, `agents: [opencode]`).
  A `claude` request with no profile, a model widened off Databricks (`claude-fable-5-2`) included, resolves to
  `anthropic·ultra`; `claude` reaches the API key via `--profile api` or `--apikey`. Through the proxy the `ultra` hop
  is signed with the vault's `CLAUDE_CODE_OAUTH_TOKEN` as a bearer token plus the `oauth-2025-04-20` beta
  (`upstream.addBeta`); a direct launch sets that token for the CLI, or leaves the CLI's own login when none is stored.
- **Google and OpenAI profiles:** `google` separates `agy` (`auth: cli`, `auth_command: ["agy","usage","--json"]`,
  `billing: subscription`, `via_proxy: false`, `gemini`/`cli` only; serves both Gemini 4 and Google AI Ultra's
  `claude-opus-5-5` / `claude-sonnet-5-5` `3p` quota bucket, tracking `gemini-*` and `3p-*` quota holds independently)
  from `gemini-api` (`auth: key`,
  `header: "x-goog-api-key"`, `secret_ref: "GEMINI_API_KEY"`, `via_proxy: true`). `openai` separates `chatgpt`
  (`auth: cli`, `auth_command: ["codex","login","status"]`, `billing: subscription`, `via_proxy: false`,
  `codex`/`cli` only) from `openai-api` (`auth: key`, `Authorization: Bearer`, `secret_ref: "OPENAI_API_KEY"`,
  `via_proxy: true`). Status-only CLI profiles (`agy`, `chatgpt`) never admit `pi` or `opencode` cells.
- **Effort and `TierEntry.profile`:** `pins`, `agent_pools`, and `tiers` carry optional `profile` and `effort`
  (`minimal|low|medium|high|xhigh`). Launchers, headless drivers, and proxy codecs propagate `--effort` and clamp
  unsupported levels (`minimal` -> `low` on `claude`/`agy`/Gemini/Anthropic; `xhigh` -> `HIGH` on Gemini, `max` on
  Anthropic) with `loss.Degraded` notes.
- **Reports, not refusals:** unknown wire, surface, auth or billing values still load and appear in `Issues()`;
  `Drift()` marks each overlay row `added`, `changed` (with fields) or `redundant`.

## Defaults and load order

`internal/assets` embeds these JSON documents, each with a top-level `schema`: `providers/`, `models/` (model catalog),
`routing/` (routing table) and `prices/` (read by `internal/observe/price`).
`gateway resolve` loads each of providers, models and routing in this order and keeps the first that decodes:

1. The vault overlay of that name (`providers`, `models`, `routing`).
2. The embedded asset.
3. The built-in Go table (`registry.builtinDefaults`, `defaultModelRows` and `defaultRoutingTable` in `internal/gateway`).

`claude-code vault overlay --set <providers|models|routing>` runs the same loader the reader uses (`checkOverlay`,
`internal/gateway/overlay_cache.go`) and stores nothing when it fails: it prints `overlay "<name>" not stored:
<loader error>` and exits 2. Other overlay names take any valid JSON. A `models` or `routing` overlay already in the
vault that its loader rejects is skipped for the embedded asset, and the read logs `gateway: stored overlay rejected;
shipped defaults are in use overlay=<name> error=<loader error>` once per vault file state.

A catalog row may carry `thinking` (`route.ThinkingMode`): which Anthropic `thinking` shapes the model accepts, as
measured against the serving endpoint.

| Mode | Accepted | Rejected with HTTP 400 |
| --- | --- | --- |
| `budget` | `enabled` with `budget_tokens`, `disabled` | `adaptive` |
| `adaptive` | `adaptive`, `disabled` | a token budget |
| `adaptive_only` | `adaptive`, or no `thinking` field | a token budget, `disabled` |
| `level` | gemini wire: `thinkingLevel` (`LOW`, `MEDIUM`, `HIGH`) | any `thinkingBudget` |

The proxy fits each Anthropic-wire request to the hop's model (`ladder.Config.Thinking`,
`anthropic.Codec.FitThinking`): under an adaptive mode `enabled` becomes `adaptive` and the budget is recorded as a
dropped `thinking.budget_tokens`; under `adaptive_only` a `disabled` field is left out. The Pi pool sets
`compat.forceAdaptiveThinking` for the same models, so `--effort` reaches the model as `output_config.effort`. A model
with no mode is relayed unchanged. Under `level` the gemini codec (`gemini.Codec.FitThinking`) replaces a
`thinkingBudget` with a `thinkingLevel` (up to 2,048 `LOW`, up to 8,192 `MEDIUM`, above `HIGH`; a negative budget
leaves the level to the model), recorded as a `degraded` loss; `gemini-4-argon` is such a model (measured 2026-12-07).

The same pass fits two more Anthropic-wire fields (`anthropic.Codec.FitParams`): under an adaptive mode `temperature`,
`top_p` and `top_k` are dropped, and under `adaptive_only` a forced `tool_choice` (`any` or `tool`) is sent as `auto`,
recorded as a `degraded` loss. `claude-fable-5-2` is an `adaptive_only` row.

### Request limits a model enforces

A row's `family` may be any vendor name a provider serves (`llama`, `grok`, `gemma`, ...); a row without `tier` holds
facts only and no tier ask selects it. Facts, each measured as HTTP 200 or 400 against the serving endpoint:

- `context_window`: the largest prompt the endpoint accepts, read from the refusal of one slightly over it (GPT rows
  refuse above 922,000 or 272,000 tokens, not at the advertised total). `pick` puts it and `max_output` on
  `route.Resolved`, so a dispatch record names them and each agent is sized from the route: Copilot gets
  `COPILOT_PROVIDER_MAX_PROMPT_TOKENS` (less the output where the two share one window), Claude Code gets
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` for a model that is not Claude and `[1m]` for a 1M opus or sonnet, Codex its catalog
  entry, OpenCode a `limit`, and Pi the window of its `models.json` or, on a warm worker, of `/turn-setup`.
  `claude-code doctor model-windows` names rows without one. The proxy words every overflow refusal as `prompt is too
  long`, which the agents answer by compacting and trying again.
- `max_output`: the proxy lowers `max_tokens`, `max_completion_tokens` or `max_output_tokens` above it to it
  (`ladder.Config.MaxOutput`, `CapTokens` on the anthropic, openai and responses codecs), recorded as a `degraded` loss.
- `schema_drop`: JSON Schema keywords the model rejects in tool `parameters` (for example `["pattern", "format"]`);
  the openai codec removes them at every depth (`ladder.Config.SchemaDrop`, `openai.Codec.DropSchemaKeywords`) with
  one `dropped` loss per request. Property names under `properties` are kept.
- `fixed_effort`: a responses model that refuses a `configuration_update` item (gpt-5-5 and older), so Pi gets
  `supportsMidConvoEffort: false` for it.
- `min_effort` / `no_store` / strict Pi `models.json`: Go generates `models.json` with strict Pi 1.6.0 fields
  (`$schema`, `type: "chat"`, `name`, catalog `reasoning`, `input`, explicit `contextWindow`/`maxTokens`,
  non-omitempty `cost` USD/Mtok from `observe/price`, and per-wire `compat` including `supportsTemperature`,
  `supportsStore`, and `supportsMidConvoEffort`) under the existing `wire-profile[-g]` provider keys, marks levels below
  `min_effort` unsupported (`thinkingLevelMap`), and atomically rewrites `models.json` via `(*pi.Pool).UpdateModels`
  whenever the vault `models` or `providers` `overlayDigest` changes (`pi.PoolModelFacts`, `poolModel`).
- `content_parts`: the chat endpoint answers with `content` as an array of typed parts (`reasoning` with `summary`
  entries, `text`) where clients expect a string. For a same-wire reply the proxy decodes it and writes it again
  (`ladder.Config.ContentParts`, `dialect.NormalizeResponse` / `NormalizeStream`): text parts become the `content`
  string and reasoning summaries become `reasoning_content`, recorded as one `degraded` loss. The openai decoder
  reads the parts shape for every model, so a translated reply needs no fact.
- `text_calls`: the model at times writes a tool call as text or reasoning and ends its turn, or (gpt-oss) names a tool and
  then sends its arguments and its reasoning in one chunk, so a client that reads the reasoning first loses the call.
  The proxy writes the reply again with the reasoning first, and when a turn ends without a call but with an object that
  can only be meant for one offered tool, it makes that call (`dialect/textcall.go`, `ladder.Config.TextCalls`): the
  object names the tool, or is the only fit among tools with required keys, or fills every property of just one. A key
  the schema lacks, a tie, or a turn cut off by its token limit leaves the reply as it is.

A request without the field, a model without the fact, or a model without a row is relayed unchanged.

The proxy names what a request lost on the answering hop in the `X-Harness-Losses` response header, as
`<kind>:<path>` entries (at most 16), for example `degraded:max_completion_tokens`. A reply-side loss is known only
after the headers are sent, so it is in the usage ledger alone. No loss fails a request.

A request translated onto the Anthropic wire that names no `cache_control` gets prompt-cache breakpoints
(`anthropic.withBreakpoints`): the system end (the tools end when there is no system) and the last turn's last block.
A request that names its own, and every same-wire request, is sent as it came. Measured 2026-12-07 on an
OpenAI-shaped call: 17,529 tokens written on the first call and read on the second; before, 0 on both.

## Per-model wires, request headers and the GitHub listing

- **`model_wires` option:** maps a model id prefix to a wire (github: `gpt-` and `grok-` -> `responses`); the longest
  prefix wins (`registry.ModelWire`). `groupModelsByWire` takes a served listing's wire first, then `model_wires`, then
  the provider `wire`. Databricks keeps its own catalog-first inference.
- **`headers` field:** non-secret request headers that `internal/proxy/upstream` sends on every call to the provider;
  the overlay merges them by name, like `options`. The github row sets `Copilot-Integration-Id` and `Editor-Version`,
  without which Gemini models answer `model_not_available_for_integrator`.
- **GitHub listing:** a plan that can reach github re-lists each stale github login through `GET <base_url>/models`
  (`inventory.FetchGitHubModels`) into the served cache under catalog ids, each with the listing's own spelling in
  `served` (`reach.ServedModel.Served`); `registry.ServedIn` sends that spelling upstream and uses the dots rule only
  for a model the listing does not hold, so `gpt-4o-2024-05-13` keeps its dashes. A row is ready when its
  `policy.state` is `enabled` or absent, and its wire comes from `supported_endpoints` (chat, then responses, then
  messages). A failed
  fetch keeps the old listing and is recorded on the entry (`ServedCache.PutFailure`: `failures`, `retry_at`); plans
  skip the fetch until `retry_at` (1 minute, doubling per failure, capped at 5), and a success clears it.
  `gateway models` shows `listing fetch failed Nx, retry in …` in STATE. Any provider with a listing is
  served-checked, so an unlisted model fails with the nearest served ids.

## Inventory (`internal/provider/inventory`, `internal/core/reach`)

Availability is a closed list: `inventory.Build` crosses provider, profile, agent, runner and model into cells and
keeps only those backed by login state (`state/providers/login-state.json`) and the served-model cache
(`state/providers/served-cache.json`, 24 h TTL). A missing cell carries an `UnavailableReason`. Observed holds live in
`state/providers/quota.json` (`routing/quota`); per-login concurrency slots in `routing/slots` (default cap 24).

**Cooldowns.** Every hold ends by itself, and `pick` reports it as a `quota` skip. The proxy walker
(`internal/proxy/ladder`) writes all of them into `quota.json`: `rate_limit` (429, or 503/529 with Retry-After: the
Retry-After value, else 1 min; login-wide, model for a per-minute-token 429), `quota` (the provider's reset, else
30 min; model), `failure` (5xx, timeout or transport error: 2 s doubling per consecutive failure up to 2 min, jittered,
or longer when Retry-After says so; model, login-wide for a refused dial), and `auth` (401/403: 5 min, login-wide).
Databricks and AI Gateway holds are scoped by `(LoginID, AuthKind, Surface, ModelID)` (`surface_holds` and
`surface_gateways` in `quota.json`, recorded via `quota.Tracker.RecordSurface*` and `RecordGateway`), so a 429 or
`$100/user/mo` cap on `(databricks·dev, oauth, gateway)` never blocks `(databricks·dev, m2m, gateway)` or
`(databricks·dev, *, serving)`. Its reading (`meter.GatewayLimits`, schema 1: observation time, Retry-After, and the
lower-cased names of any `x-databricks-gateway-*` headers, never their values) is recorded while the hold runs.
The provider's own hold (`until`, `reason`) and the harness's backoff (`own_until`, `own_reason`, `strikes`) are
separate fields of one row and the later of the two decides; a success clears only the harness's part. Retry-After
is clamped to 24 h. The walker checks holds again
before each hop and records a held hop as skipped without sending it. When it sends nothing, or the planner admits no
hop, it answers 503 with `Retry-After` set to the soonest hold end. A `login-state.json` `error` health mark expires
after `reach.CondemnHold` (10 min). `unserved` model marks there last 24 h; a `deprecated` one (the provider's own
answer for that model on that login) lasts 30 days, and `claude-code configure vscode --models` leaves a model so
marked out of that profile's picker list (`inventory.IsModelDeprecated`).

A Databricks listing row keeps its `task` (`reach.ServedModel.Task`, for example `llm/v1/chat`). A row whose task
is known and is not a chat task is left out of an agent's model list, is skipped by the planner as `unserved` with
the task named, and shows as `not chat (<task>)` in `gateway models`; a row with no task is treated as chat.

Each cached listing is stored per login with the workspace `host` it was read from (`inventory.ServedEntry.Host`),
so a model row is keyed by provider, profile, host and model id. `claude-code gateway models` prints those rows
(`schema` 1: `provider`, `profile`, `host`, `model_id`, `served`, `wire`, `ready`, `state`, `fresh`), and
`claude-code configure vscode --models` writes the same `model_id` and `host` into the editor's model rows. A JSON
row's `limits` holds both observations of the token limits, `listed` (the provider's listing) and `catalog` (the
catalog fact the proxy caps by); neither replaces the other.

`claude-code databricks check` (`internal/dbx`, auto-importing `~/.databrickscfg` when needed, probing workspace auth
and listings concurrently with a 5-minute `served-cache.json` fast path and one shared lazy vault `auth.Acquirer`
unless `--refresh` or `--all` is passed, and verifying missing/stale catalog models) and
`claude-code gateway models --discover` (defaulting to `--group all`, skipping fresh `<7d` non-failed
and `<24h` deterministic-4xx cells unless `--all`, with `--full` for non-catalog endpoints) store one `reach.db` row
per `(Profile, Auth, Group, Model)` on provider `databricks`, caching Unity Catalog `system.ai.*` listings per workspace
host (`databricks:gateway:<host>`). `--provider ai-gateway` is accepted as a selector for `--provider databricks --group
gateway`, and `internal/gateway/verified.go` normalizes legacy `ai-gateway·gw-<profile>` and SP section rows onto their
workspace profile automatically.

## Resolving a request (`internal/provider/routing/pick`)

`pick.Plan` is the one planner for both `gateway resolve` previews and dispatch; it does no I/O and reads no clock.

1. The request is a `route.Overlay` (agent, provider, profile, model, runner, tier, effort, pool, fallback, direct).
2. Defaults: `fallback` and `pool` from the routing table (`none` when fallback is absent), `tier` from
   `classify.FastHeuristic` on the task. An explicit `--fallback` overrides the table.
3. The agent's pin from the routing table seeds the primary target; an explicit tier or pool drops the pin, and every
   selector given in the overlay replaces the pin's value. Catalog aliases (`opus`, `sonnet`, `fable`) canonicalize.
4. An explicit model must be served in the requested scope, else the plan is empty with `requested model is not
   served` and up to three nearest served ids. No model is substituted.
5. Every inventory cell is checked; failures go to `skipped` with a gate (`row`, `surface`, `login`, `held`, `quota`,
   `slots`, `unserved`, `model`, `mode`, `duplicate`). The best primary becomes the `lead` hop; `fallback`
   (`none|pin|pool|agents|all`) decides which other cells follow as `pin`, `sibling`, `agent`, `overflow` or `local` hops.

`--fallback pool` keeps the selected agent and pool, tries the same model on other available principals/profiles,
then other available models in the selected tier. It respects explicit profile, auth, surface, runner and model
selectors; an explicit model never changes. It does not import other agents' pins. Missing models and current
holds are skipped using the existing inventory and quota observations. `--fallback none` retains a single hop.

For one Databricks entry point across workspaces, use `--pool databricks --tier fast|standard|deep|frontier` and
configure `claude-code configure routing pool=databricks fallback=pool`. Each workspace already contains both
M2M and U2M credentials, with M2M preferred; credentials, grants and quota remain isolated by principal/workspace.
`databricks login` completes without user reauthentication when M2M succeeds; use `--user` to request U2M explicitly.
`claude-code gateway models --provider databricks --group tier` shows the union of listed ready chat models by
catalog tier and surface, with the profiles listing each model. Listings are not proof of successful inference.
The Databricks pool includes both verified serving and AI Gateway cells as endpoint options. Serving wins when
otherwise equally ranked; an unavailable or held cell can fall through to the other surface. Each keeps its
existing API path and principal/surface quota tracking. Use `--surface serving` or `--surface gateway` to select
one endpoint explicitly; `--pool ai-gateway` remains a gateway-only selector. AI Gateway has no implicit standalone
account: it uses the workspace profiles' credentials.

[Databricks unified authentication](https://docs.databricks.com/aws/en/dev-tools/auth/unified-auth) shares credential
configuration across tools; the [Go SDK](https://github.com/databricks/databricks-sdk-go) selects a working auth
strategy for a workspace. The harness pool adds routing across workspaces and endpoint surfaces while retaining
their separate identities and permissions.

Equally good logins of one hop are picked by least load. When the request names a model and the caller has a
session (`pick.Input.Session`: the proxy client's token, or a continued dispatch's `--session`), the pick is a
rendezvous hash of session and login instead, so one conversation stays on one login and its prompt cache stays warm.

**Runner defaults.** The routing table may carry `runner_defaults` rows (`table.RunnerDefault`: `agent`, `provider`,
`family`, `runner`, `evidence`, `verified`). When a request names no runner, a cell with a row leads on that runner:
it stands in for the pin's runner and takes the tier row's place. A cell without a row, and any request with
`--runner`, is planned as before. A row is added only for a cell `doctor live --cell` verified (`docs/reference/agents.md`).
The shipped rows (2026-12-07, `memory/reports/2026-12-07-pi-cell-sample.md`) make `pi` the default on Databricks
for `claude`, `copilot` and `opencode` on family `claude`, `codex` on `gpt` and `gemini` on `gemini`. A vault
`routing` overlay that names no `runner_defaults` inherits the shipped rows; one with its own list, even `[]`, keeps
it (`shippedRunnerDefaults`).

**Agent pools.** The routing document may carry `agent_pools` (`route.PoolCatalog`): a `default` profile name and
`profiles`, each a `route.PoolTopology` with a `middle` and a `leaf` tier (`agent_type`, `route` overlay,
`warm_workers`, `max_workers`, `idle_ttl_seconds`, `spread_profiles`, `capabilities`), `max_depth` (absolute trace
depth cap, default 6), `max_levels` (levels inside one sub-tree, default 2) and `cooldown_ms`. The shipped
`opencode-pi` profile puts the middle on `opencode` / `databricks` / `claude-sonnet-5-5` / `serve` and the leaf on
runner `pi`, pool `databricks`, tier `fast`. A vault `routing` overlay with no `agent_pools` inherits the shipped one
(`gateway.ResolvePoolTopology`). Readers: the daemon's Pi and opencode pools (worker bounds), `agents dispatch
--runner pi` (the tier is chosen from the trace by `ChooseSubtree`) and `plan run` orders, and the
dispatch depth report (`docs/reference/agents.md`). Pool and driver log lines (`internal/platform/logx`, text, level
info and above) go to the process's stderr: for the daemon that is `state/proxy.log`.

The `RoutePlan` explains itself: `hops` in dispatch order (each with `route`, `role`, `reason` and a `trace` of
`inventory`, `health`, `selection` checks), `skipped` with gate and reason, `reason` when no hop is left, and
`decided_at`. Dispatch walks `hops` without resolving again.

## Subscription-first billing

Billing is chosen at launch. Each login bills as `subscription` (`anthropic·ultra`, `openai·chatgpt`, `google·agy`,
`github`), `api` (metered: `anthropic·api`, Databricks, AI Gateway) or free (`magnitude`, the local qwen4). A session
that starts on a subscription never moves to a metered login mid-session; its last hop is the local Magnitude model.
What the proxy learns from limits (rules 4-6) is recorded for the next launch. Each decision logs
`billing rule rule=N`.

| # | If | Then |
| --- | --- | --- |
| 1 | the launch named `--profile` or `--provider` | that route only; no failover is minted |
| 2 | the session's failover claim is held or leads | the claimed login leads the plan: Magnitude for a subscription session, Databricks for a metered one |
| 3 | the hold ended and the subscription answers | its counters clear |
| 4 | quota refusal, 429 with `Retry-After >= 60s`, `unified-status` not `allowed`, or utilization `>= hold_at` | hold until `unified-reset`, else `Retry-After`, else 30 m doubling to 5 h |
| 5 | 429 with `Retry-After < 60s` or none, before the first byte | wait it (10 s at most), replay once; a second inside 5 min is a 15 m hold |
| 6 | the subscription login answers 401/403 | the local failover serves |
| 7 | a metered Anthropic login (`billing: api`) answers 401, 403, or a 400 classified auth or quota, before the first byte | a Databricks hop serving the same model; the client reads Anthropic's message when no hop serves |
| 8 | a dispatch that names no pool, provider or profile, with `subscription.leaves` on | subscription while utilization `< leaf_below`, else failover while credit is left, else the standing pool |

- **Per-model holds:** a hold covers the called model when the answer names it or is a per-minute token limit
  (`limitModel`, `internal/proxy/ladder/walker.go`), else the whole login; the reading's `model` field in
  `quota.json` says which.
- **Tier step-down:** a launch on the default model whose model is held on its subscription starts one tier lower
  while that tier is served and free (frontier, deep, standard, fast; `stepDownLaunch`,
  `internal/gateway/billing.go`) and notes `<model> is held on <login>; starting on <next>`. An explicit `--model`
  is kept and noted `running it as asked`.
- **Launch chain:** when the subscription is still held after the step-down, the launch tries the same provider's
  metered login from `fallbacks`, then the Databricks pool, and starts on the first that serves the model
  (`chainLaunchPlan`).
- **First-party API key off unless asked (owner, 2026-12-13):** `anthropic·api` ships with `pools: ["manual"]`, so
  no pool, tier, fallback or launch chain reaches it (`ProfileSpec.ManualOnly`, `failoverProfile`); `--profile api`
  routes to it.
- **Claim:** a launch that names no route mints `SessionClaims.Failover` (`sessionFailover`,
  `internal/gateway/session_route.go`): a subscription login gets a local Magnitude profile (`localFailover`),
  planned for Magnitude's own model; a metered Anthropic login gets the first Databricks hop for its model
  (`databricksFailover`). `withFailover` adds that login as a sibling hop and `admitClaimed` admits it.
- **Metered hops skipped:** in a session whose lead hop bills as a subscription, the walker skips every metered hop
  (`Walker.skipMetered`) and records `skipped: metered login in a subscription session` as the try; Magnitude is
  never metered.
- **Resume:** `--resume` or `--continue` with no route flags inherits the session's recorded route; route flags plan
  anew. Either may land on another login, noted `this session ran on <a>; resuming on <b>`, and the session record
  takes the new route.
- **Static keys:** a 401 from a login whose credential is a static key (vault or environment) is not replayed after a
  remint (`staticCredential`, `internal/proxy/upstream/caller.go`); only minted tokens are refreshed and retried.
- **Rule 7 class:** `Walker.apiRefused` (`internal/proxy/ladder/walker.go`) fires on status 400, 401 or 403 whose
  `upstream.Classify` kind is `auth` or `quota`, on a hop with provider `anthropic` and `billing: api`. A 400 counts
  only when `inventory.ClassifyHTTP` matches a quota phrase (`insufficient_quota`, `quota exceeded`, `billing`,
  `credit balance`, `usage limit`) or an invalid-key phrase; an ordinary invalid-request 400 and a 403 that names the
  AI Gateway reach the client unchanged. The log line carries the scrubbed upstream message.
- **Rule 7 failover:** while the metered login is held (5 m after a 401/403; its model for `Retry-After`, else 30 m,
  after a quota answer), the Databricks hop leads and logs `rule=7`. When it also fails, the client gets Anthropic's
  answer, not Databricks'. A launch that named `--profile` or `--provider` stays one hop (rule 1) and gets the
  400/401/403 itself.
- **State:** `quota.Tracker.RecordSubscription` (`internal/provider/routing/quota/subscription.go`) keeps each
  login's last `anthropic-ratelimit-unified-*` reading, the rule behind its hold and its counters under
  `subscriptions` in `state/providers/quota.json`; a reading is written only when it moves by 0.01 or its status
  changes.
- **Bars and switch:** the routing overlay's `"subscription": {"hold_at": 0.95, "leaf_below": 0.80, "leaves": false}`
  (`table.Subscription()`); the proxy reads `hold_at` per answer, so a changed overlay needs no restart.
- **Credit:** `claude-code usage credit [--set <usd> | --rm] --provider P --profile P [--expires YYYY-MM-DD]` keeps
  `meter.Credit` grants in the vault overlay `credit`; `budget.CreditLeft` is the grant minus charged spend since it
  was set. No grant, or an unreadable ledger, counts as credit left.
- **Statusline:** a subscription session shows weekly remaining quota as `7d:N%`, or `7d:N% · failover rN until HH:MM`
  while held (without profile or provider names).

## What the running proxy reads live

The proxy daemon reads the vault's overlays through one snapshot keyed on `state/vault-v1.db`'s modification time and
size (`loadOverlaySnapshot`, `liveOverlay` in `internal/gateway/overlay_cache.go`). An unchanged file costs one
`stat` per read. A changed file is opened once and its overlay, env and secret-name rows are hashed
(`overlayDigest`); the tables are decoded again only when that digest moved, so a token mint or backoff write to the
vault's cache bucket costs one open and one compare.

| Read live, no restart | Where |
| --- | --- |
| `providers` overlay: endpoint, auth kind, `secret_ref`, surface, billing, served ids | planner and each send |
| `models` overlay: thinking shapes, `max_output`, schema keywords, content parts | each hop |
| `routing` overlay and agent records: pins, ladders, `subscription` bars | each plan and answer |
| Key and PAT secrets (`vault rotate-secret`), M2M client secrets | each `Acquire` |
| `proxy-teams` overlay | the daemon's file watch |

A reload that fails, such as an unreadable vault, serves the last good snapshot, logs one warning per run of failures
and is tried again after 2 s. Nothing is refused for it.

These still need `claude-code gateway proxy --restart`:

- **Binary and listener:** a new build is served only by a new daemon process. On Unix, `--restart` (and
  `--restart --if-changed` when no warm `opencode` leases or detached dispatches are active) asks the live daemon over
  `mask.sock` (`POST /handoff`, same-UID checked) to pass a duplicate of its `:18765` listener descriptor
  (`CLAUDE_PROXY_INHERIT_FD=3`) to a detached successor (`ClaimInheritedListener` adopts and closes FD 3 at process
  entry before warm worker pools spawn), waits until the successor reaches `ServerUp` and writes `proxy.json`, and then
  retires the old daemon (`Server.Retire`) to drain in-flight HTTP/SSE streams in the background (up to 30 m, with no
  `ECONNREFUSED` gap and no 10 s `SIGKILL`). Legacy daemons without `/handoff` fall back to `Lifecycle.Stop`.
- **Router secret and session signer:** read once at start; sessions signed under the old secret end with it.
- **Direct-to-vault login & per-entry Tailscale transfer (`mask.sock` + `configure login`):** same-UID callers can seal
  credentials, fetch the active vault root key over ssh when the macOS keychain is locked, and trigger provider logins
  through `mask.sock` (`POST /vault/seal`, `POST /vault/key`, `POST /auth/login`), triggering `MaskServer.Reload` and
  `lazyVault.Forget` on writes with zero secret bytes logged. `claude-code configure login --provider P [--profile ID]
  [--remote HOST] [--peers H1,H2]` combines direct-to-vault secret/PKCE capture with shared Tailscale `OpenURLForward`
  reverse-tunnel browser login (`remote.ConfigureLoginOpener`) and named-entry transfer (`remote.PushVaultEntries`,
  `remote.PullVaultEntries`; machine-scoped entries like `REMOTE_HOST` are never bulk-synced).
- **OAuth access token held in memory:** a sign-in from another process is used after the held token expires or an
  upstream 401 or 403 drops it (`lazyVault.Forget`).
- **Credentials read from the daemon's environment:** an env value wins over the vault and is fixed at start.

## Model ids carry no route

`route.ModelID.Valid` rejects `:`, `@`, `·`, `[`, `]`, `\`, empty or dot path segments, and a leading provider name
(`anthropic/claude-opus-5-5`). Pass provider and profile as their own selectors; a vendor namespace that is not a
provider id stays valid.

```bash
claude-code gateway models [--provider P] [--profile P] [--format text|json]
claude-code gateway resolve <agent> [--provider P] [--profile P] [--model M] [--runner R] [--tier T]
  [--effort E] [--pool P] [--fallback none|pin|pool|agents|all] [--direct] [--task "..."] [--format text|json]
claude-code gateway probe --provider ai-gateway --model M [--profile P] [--wire W] [--timeout 30s]
  [--format text|json]
claude-code gateway ultra-rotate [--tier standard|deep|frontier] [--no-databricks]
  [--no-offset-gemini] [--gemini-api] [--peek] [--format text|json]
claude-code vault overlay <--get|--set|--rm> <providers|models|routing> [JSON]
claude-code databricks profiles | check [-p P] [--refresh] | login [-p P] [--remote H] | import [<file>] [--apply]
claude-code databricks env [-p P] [--auth m2m|oauth] [--exec -- <args...>] | credential --host <url>
claude-code doctor credentials                             # read-only credential health
```

`gateway probe` calls one model once on its `ai-gateway` cell and once on the paired workspace's `databricks`
serving cell (one request of at most 16 tokens per side) and prints them side by side: reachable (a 2xx answer),
HTTP status, connection setup (`connect_ms`), time to first byte and total latency from the ready connection, and
whether the body decodes with the wire's codec (`reach.ProbeReport`, schema 1). It stores nothing itself: no
`reach.db`, quota or ledger row, and it reads listings from cache only. It acquires the credential through the usual
path (`internal/provider/auth`), which may cache a minted token in the vault. Findings exit 0; `--wire` forces one
wire on both sides, and without it a model no listing names is shown as `not listed` and is not called.
