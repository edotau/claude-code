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

- **Rows:** `ai-gateway`, `anthropic`, `databricks`, `github`, `google`, `magnitude` and `openai` ship as providers;
  each holds `ProfileSpec` accounts keyed by profile id. A provider with no profile rows acts as its own profile.
- **Overlay:** the vault overlay `providers` (`claude-code vault overlay --set providers '<json>'`) replaces a default
  row by provider id and merges profiles by id; set `disabled: true` to drop a default profile. Profiles inherit the
  provider's endpoint, auth and billing defaults. See [the canonical fields](routing-schema.md#31-registry-catalog-and-routing-table).
- **Secret fields hold vault names, never values.** Default name: `<PROVIDER>[_<PROFILE>]_<SUFFIX>` (`SecretName`).
- **Audience:** `ProfileSpec.Takes` checks the profile's `agents` map and each binding's `runners.allowed` for
  requests that do not name the profile. Empty allowed lists do not narrow the runner.
- **Databricks workspaces:** profiles are configured or imported, not a fixed set of three. `ProfileSpec.Principals`
  expands configured credentials in M2M, OAuth, PAT order, or OAuth first where the user sign-in leads. The lead is
  the routing overlay's `"principal": "m2m"|"oauth"`, else by machine: the user sign-in on WSL, whose own browser can
  renew it, and the service principal everywhere else (`leadPrincipal`, `internal/gateway/principals.go`). It orders
  the planner's hops (`pick.Input.Principal`) and every walk of a profile's principals, including the token
  `claude-code databricks api|env` and the `bin/databricks` shim use (`Registry.SetLead`). `claude-code databricks
  import [--apply]` groups `~/.databrickscfg` sections by normalized host. The canonical profile stores
  `endpoint.host` and `auth.m2m.client_id`; `auth.m2m.client_secret_ref`, `auth.u2m.secret_ref` and
  `auth.pat.secret_ref` name secrets. `--pool ai-gateway` selects the gateway surface of workspace profiles
  (`/p/<profile>/g` on the proxy).
- **Anthropic profiles:** `ultra` uses `auth.kind: cli`, subscription billing and a Claude CLI binding. `api` is a
  manual profile for the Messages API key (`ANTHROPIC_API_KEY`) with an OpenCode CLI/Pi binding.
  Through the proxy the `ultra` hop
  is signed with the vault's `CLAUDE_CODE_OAUTH_TOKEN` as a bearer token plus the `oauth-2025-04-20` beta
  (`upstream.addBeta`); a direct launch sets that token for the CLI, or leaves the CLI's own login when none is stored.
- **Google and OpenAI profiles:** `google` separates `agy` (`auth.kind: cli`, `auth_command: ["agy","usage","--json"]`,
  `billing: subscription`, `via_proxy: false`, `gemini`/`cli` only; serves both Gemini 4 and Google AI Ultra's
  `claude-opus-5-5` / `claude-sonnet-5-5` `3p` quota bucket, tracking `gemini-*` and `3p-*` quota holds independently)
  from `gemini-api` (`auth.kind: key`,
  `header: "x-goog-api-key"`, `secret_ref: "GEMINI_API_KEY"`, `via_proxy: true`). `openai` separates `chatgpt`
  (`auth.kind: cli`, `auth_command: ["codex","login","status"]`, `billing: subscription`, `via_proxy: false`,
  `codex`/`cli` only) from `openai-api` (`auth.kind: key`, `Authorization: Bearer`, `secret_ref: "OPENAI_API_KEY"`,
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
The loaders in `internal/gateway/gateway.go` handle the three routing inputs differently:

1. `LoadProviderRegistry` merges the `providers` overlay with embedded defaults and retries with built-in defaults
   on error, still reading the overlay.
2. `LoadModelCatalog` tries the `models` overlay, then `models.DefaultCatalog()`. If that fails it attempts to decode
   `assets.RoutingDefaults()` as a catalog, not a built-in list of model rows.
3. `LoadRoutingTable` uses `baseRoutingTable` (valid `routing` overlay with shipped defaults, embedded table, then
   `defaultRoutingTable`) and applies valid agent records with `WithPins`.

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

[The catalog schema](../../internal/assets/models/models.schema.json) requires a positive `context_window`.
`doctor model-windows` checks the effective catalog for zero windows, not missing reply limits. On `route.Resolved`,
zero limits are unknown and omitted. The `gateway models --format json` inventory instead separates `limits.listed`
from `limits.catalog` so provider observations do not replace catalog facts.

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
- `fixed_effort`: a Responses model that refuses mid-conversation effort changes (for example `gpt-5-5`), so Pi gets
  `supportsMidConvoEffort: false` for it.
- `min_effort` / `no_store` / strict Pi `models.json`: Go generates `models.json` with strict Pi 1.6.0 fields
  (`$schema`, `type: "chat"`, `name`, catalog `reasoning`, `input`, explicit `contextWindow`/`maxTokens`,
  non-omitempty `cost` USD/Mtok from `observe/price`, and per-wire `compat` including `supportsTemperature`,
  `supportsStore` and `supportsMidConvoEffort`) under `wire-profile[-g]` provider keys. On Responses, levels below
  `min_effort` map to null in `thinkingLevelMap`. `(*pi.Pool).UpdateModels` rewrites `models.json`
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

- **`model_naming.model_wires`:** maps model ID prefixes to wires (GitHub: `gpt-` and `grok-` to `responses`).
  The longest prefix wins (`registry.ModelWireFor`). `groupModelsByWireFor` prefers a listing's wire, then a prefix
  match, then the provider wire. Databricks keeps its own catalog-first inference.
- **`endpoint.headers_add`:** non-secret request headers sent by `internal/proxy/upstream`.
  The GitHub row sets `Copilot-Integration-Id` and `Editor-Version`,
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
(`schema` 1, `rows` with `provider`, `profile`, `model_id`, `served`, `wire`, `ready`, `fresh` and optional
`host`, `tier`, `state`, `task`, `limits`), and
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

The proxy daemon renews these rows (`renewReachChecks`, `internal/gateway/verified.go`): hourly, it re-probes only `ok`
rows that expire within 48 hours. It stores passes only, so an offline or signed-out machine keeps its current rows until
they expire, and it backs off to one try a day while a row stays due. Failed and untested rows still need `--discover`.

`gateway models --discover --full` checks every listed version, including older models outside the catalog.
For a bounded repair, use `--model <exact-plain-id> --profile <workspace> --auth m2m|oauth|pat --timeout 25s`.
The model must appear in that surface's listing; aliases and replacement models are not substituted. `--all`
rechecks fresh rows. Each inference request defaults to a 30-second deadline. A successful check requires a bounded,
decodable response with inference output; empty, malformed, failed, oversized, or interrupted 2xx responses are
stored as `fail/invalid_response` with their observed HTTP status. Listings alone never create verified rows.

On 2026-12-17, the six older listed models (`claude-opus-4-1`, `claude-opus-4-5`, `claude-opus-4-6`,
`claude-sonnet-4-5`, `gpt-5-1`, `gpt-5-2`) completed serving inference on dev/qa/prod with both M2M and OAuth.
All six also completed small Pi and OpenCode requests through the canonical launchers and loopback proxy.
Gateway returned `403/budget_exceeded` on all six workspace/principal cells while paired serving requests succeeded;
the existing $100 monthly limits remain unchanged. This is external quota unavailability, not a missing grant or
a verified Gateway route. See [sanitized route evidence](../evidence/2026-12-17-databricks-routes.json).

## Resolving a request (`internal/provider/routing/pick`)

`pick.Plan` is the one planner for both `gateway resolve` previews and dispatch; it does no I/O and reads no clock.

1. The request's `route.Overlay` accepts `agent`, `provider`, `profile`, `account`, `auth`, `surface`, `model`,
   `runner`, `tier`, `effort`, `pool`, `fallback`, `direct` and `env`.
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
configure `claude-code configure routing pool=databricks fallback=pool`. Where both M2M and U2M are configured,
M2M is preferred. Credentials, grants and quota remain isolated by principal and workspace.
`databricks login` completes without user reauthentication when M2M succeeds; use `--user` to request U2M explicitly.
`claude-code gateway models --provider databricks --group tier` shows ready chat models by catalog tier and
surface. Serving chat rows need both listing readiness and an `ok` reach check less than seven days old on that
profile and surface. The full listing keeps unverified rows with `ready: false` and a `not verified` state. Gateway
rows require their own current `ok` checks; serving checks never qualify them. Login, quota and runner checks still
apply at resolution. The Databricks pool includes both verified serving and AI Gateway cells as endpoint options.
Serving wins when otherwise equally ranked; an unavailable or held cell can fall through to the other surface. Each
keeps its existing API path and principal/surface quota tracking. Use `--surface serving` or `--surface gateway` to
select one endpoint explicitly; `--pool ai-gateway` remains a gateway-only selector. AI Gateway has no implicit
standalone account: it uses the workspace profiles' credentials.

[Databricks unified authentication](https://docs.databricks.com/aws/en/dev-tools/auth/unified-auth) shares
credential configuration across tools; the [Go SDK](https://github.com/databricks/databricks-sdk-go) selects a
working auth strategy for a workspace. The harness pool adds routing across workspaces and endpoint surfaces while
retaining their separate identities and permissions.

Equally good logins of one hop are picked by least load. When the request names a model and the caller has a
session (`pick.Input.Session`: the proxy client's token, or a continued dispatch's `--session`), the pick is a
rendezvous hash of session and login instead, so one conversation stays on one login and its prompt cache stays
warm.

**Adaptive selection.** For `--pool`, `--tier` or `--runner auto`, the planner ranks eligible, unpinned leads
before applying table order; `--runner auto` also compares runners within an agent model pin. It prefers cells
outside the first minute after a hold, fewer transient failures and timeouts, reasoning support for high or xhigh
effort, lower median first-token time (at least two samples), higher median input-cache share from observed usage
(at least two samples), then a compatible idle coworker. An active hold still excludes the cell. The hop reason
reports the selected route's signals. Explicit model, profile, surface and runner choices remain filters; fallback
policy and agent pins still apply.

The snapshot reads at most 24 distinct dispatches for the agent from the last 32 KiB of `dispatch/sessions.jsonl`,
at most 128 KiB each. It groups the last day's observations by agent, provider, profile, principal, surface, model,
wire, runner, tier and effort. Missing or unusable history adds no preference. Successful observations need a
confirmed terminal event and must not be silent no-ops; only transient errors and timeouts contribute failure
observations. Transport timing, cache use and dispatch completion do not measure answer accuracy. These bounded
samples describe past workloads; they do not establish which route will be fastest for a new task.

Warm affinity requires `ResolveFlags.Affinity` from the actual launch scope. Pi matches canonical workdir and tool
mode; OpenCode matches its existing binary/environment pool key. Records need both live process identities,
matching keys and no lease or occupied seat. Old records, missing scope and resumed sessions get no preference. The
lease acquisition still decides whether a worker can be reused; affinity does not reserve capacity.

**Runner defaults.** The routing table may carry `runner_defaults` rows (`table.RunnerDefault`: `agent`, `provider`,
`family`, `runner`, `evidence`, `verified`). When a request names no runner, a row gives the default runner:
it stands in for the pin's runner and takes the tier row's place. A cell without a row, and any request with
`--runner`, is planned as before. A row is added only for a cell `doctor live --cell` verified (`docs/reference/agents.md`).
The shipped table selects Pi on Databricks for all five agents across the `claude`, `gpt`, `gemini`, `qwen`,
`kimi`, `glm`, `grok`, `llama` and `gemma` families. It also has GitHub and Magnitude rows. A `routing` overlay
inherits omitted `runner_defaults` but keeps an explicit list, even `[]` (`shippedRunnerDefaults`).

**Agent pools.** The routing document may carry `agent_pools` (`route.PoolCatalog`): a `default` profile name and
`profiles`, each a `route.PoolTopology` with a `middle` and a `leaf` tier (`agent_type`, `route` overlay,
`warm_workers`, `max_workers`, `idle_ttl_seconds`, `spread_profiles`, `capabilities`), `max_depth` (absolute trace
depth cap, default 6), `max_levels` (levels inside one sub-tree, default 2) and `cooldown_ms`. The shipped
`opencode-pi` profile puts the middle on `opencode` / `databricks` / `claude-sonnet-5-5` / `serve` and the leaf on
runner `pi`, pool `databricks`, tier `fast`. A vault `routing` overlay with no `agent_pools` inherits the shipped one
(`gateway.ResolvePoolTopology`). Readers: the daemon's Pi and opencode pools (worker bounds), `agents dispatch` on
the pi runner, named or by default (the tier is chosen from the trace by `ChooseSubtree`) and `plan run` orders, and
the dispatch depth report (`docs/reference/agents.md`). Pool and driver log lines (`internal/platform/logx`, text, level
info and above) go to the process's stderr: for the daemon that is `state/proxy.log`.

**Fan-out verification.** `internal/agents/gate.go` selects commands in the collector repository. Its
`internal/assets/layers.toml` enables `make format WHAT=go,docs`; `go.mod` independently enables `go vet ./...`
and `go build ./...`. Neither marker means no gate commands. `claude-code doctor smoke` explicitly runs live
model dispatches in temporary repositories, including fan-out and reviewer edits. The default timeout is 45 minutes.

`route.RoutePlan` contains `schema`, `request`, ordered `hops`, `decided_at` and optional `skipped` and `reason`.
Each hop has a one-based `n`, `route` and `role`. Optional `after` lists error kinds; `reason` and `trace` explain
selection. A trace entry has `gate`, `pass` and optional `reason`. A skip has `gate`, `reason` and optional `route`
and `agent`. Dispatch walks the hops without resolving again.

## Subscription-first billing

Billing is chosen at launch. Each login bills as `subscription` (`anthropic·ultra`, `openai·chatgpt`, `google·agy`,
`github`), `api` (metered: `anthropic·api`, Databricks, AI Gateway) or free (`magnitude`, the local qwen4). A session
that starts on a subscription never moves to a metered login mid-session; its last hop is the local Magnitude model.
The one exception is the model offload (rule 9), on by default once a Databricks Claude model is verified.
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
| 9 | `subscription.offload` not `false`, an interactive session on a subscription login whose credential also admits Databricks profiles, and a request for a Claude model | the Databricks workspaces that serve that model, then the subscription login; a model Databricks does not serve stays on the subscription |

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
- **Dispatch fallback to Anthropic (owner, 2026-12-22):** `PlanDispatch` (`internal/gateway/billing.go`) adds one hop on
  the `claude` pin's subscription login to a Databricks-pool dispatch whose lead model is in the claude family, for any
  agent. It keeps the model, runs on the Claude CLI, and sits right after each workspace had its first try. When every
  Databricks route is held it leads the plan. It is left out while the login is held or at `leaf_below` (0.80), and for
  a call that names a provider, profile, account, auth, surface or session, uses `--fallback none|pin`, or asks for a
  model Databricks does not serve. GPT, Gemini and other families stay on Databricks. `anthropic·api` is never used.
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
- **Bars and switches:** the routing overlay's
  `"subscription": {"hold_at": 0.95, "leaf_below": 0.80, "leaves": false, "offload": true}`
  (`table.Subscription()`); the proxy reads `hold_at` per answer, so a changed overlay needs no restart.
- **Model offload (owner, 2026-12-24):** on by default wherever Databricks is set up, and turned off with
  `"subscription": {"offload": false}` (`SubscriptionPolicy.Offloads`). `claude-code claude` on its own sign-in runs
  through the proxy when the vault holds the sign-in token, the sign-in's models are listed in the served cache and a
  Databricks Claude cell is verified (`offloadReady`, `internal/gateway/session_route.go`); otherwise it starts on the
  CLI's sign-in as before. The launch sets `ANTHROPIC_DEFAULT_SONNET_MODEL`, `ANTHROPIC_DEFAULT_OPUS_MODEL` and
  `ANTHROPIC_DEFAULT_HAIKU_MODEL` from the Databricks binding's `env_set` (`offloadAliases`,
  `internal/dispatch/launch/env.go`), so the `sonnet`, `opus` and `haiku` aliases a subagent, a background call or the
  model picker uses name `databricks-claude-*` ids, and its credential also admits the Databricks profiles with a
  verified Claude cell (`offloadProfiles`). Per request, `planOffload` plans a Claude model id, with or without the
  served prefix, on the admitted workspace provider first and adds the session's own login, with the prefix cut, as
  the last hops, after at most six workspace hops so the subscription fits inside the walker's eight tries; while the
  subscription has no hop (held), the workspaces serve alone and the proxy logs `gateway: offload has no subscription
  hop`. Claude Code resolves a subagent's `haiku` to the plain `claude-haiku-5-5` whatever the alias variable says,
  which is why the plain id is offloaded too. A model Databricks does not serve (`claude-fable-5-2`, the `5-6` ids)
  keeps the subscription alone, so a session launched on one of those keeps its main model there; a prefixed id with
  no Databricks hop logs `gateway: offload fallback`. The plan cache keys such a session by its admitted profiles. A
  dispatch's requests are never offloaded here: its own route decides. With the switch off, a credential that admits
  one profile, or `--direct`, requests are planned as before.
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
| `models` overlay: thinking, `context_window`, `max_output`, `fixed_effort`, tool schema and content facts | hop fitting and Pi model configuration |
| `routing` overlay and agent records: pins, ladders, `subscription` bars | each plan and answer |
| Key and PAT secrets (`vault rotate-secret`), M2M client secrets | each `Acquire` |
| `proxy-teams` overlay | the daemon's file watch |

A reload that fails, such as an unreadable vault, serves the last good snapshot, logs one warning per run of failures
and is tried again after 2 s. Nothing is refused for it.

These changes differ in when the daemon picks them up:

- **Binary and listener:** a new build is served only by a new daemon process. On Unix, `--restart` (and
  `--restart --if-changed` when no warm `opencode` leases or detached dispatches are active) asks the live daemon over
  `mask.sock` (`POST /handoff`, same-UID checked) to pass a duplicate of its `:18765` listener descriptor
  (`CLAUDE_PROXY_INHERIT_FD=3`) to a detached successor (`ClaimInheritedListener` adopts and closes FD 3 at process
  entry before warm worker pools spawn), waits until the successor reaches `ServerUp` and writes `proxy.json`, and then
  retires the old daemon (`Server.Retire`) to drain in-flight HTTP/SSE streams in the background (up to 30 m, with no
  `ECONNREFUSED` gap and no 10 s `SIGKILL`). Legacy daemons without `/handoff` fall back to `Lifecycle.Stop`.
- **Router secret and session signer:** read once at start; sessions signed under the old secret end with it.
- **Login changes do not require a restart.** `configure login` writes through `mask.sock`; the daemon reloads
  credentials on writes. This differs from tokens held in memory or environment variables below.
- **OAuth access token held in memory:** a sign-in from another process is used after the held token expires or an
  upstream 401 or 403 drops it (`lazyVault.Forget`).
- **Credentials read from the daemon's environment:** an env value wins over the vault and is fixed at start.

## Model ids carry no route

`route.ModelID.Valid` rejects `:`, `@`, `·`, `[`, `]`, `\`, empty or dot path segments, and a leading provider name
(`anthropic/claude-opus-5-5`). Pass provider and profile as their own selectors; a vendor namespace that is not a
provider id stays valid.

```bash
claude-code gateway models [--provider P] [--profile P] [--group tier] [--format text|json]
claude-code gateway resolve <agent> [--provider P] [--profile P] [--model M] [--runner R] [--tier T]
  [--account A] [--auth KIND] [--surface S] [--oauth] [--apikey] [--verbose]
  [--effort E] [--pool P] [--fallback none|pin|pool|agents|all] [--direct] [--task "..."] [--format text|json]
claude-code gateway probe --provider ai-gateway --model M [--profile P] [--auth m2m|oauth|pat] [--wire W] [--timeout 30s]
  [--format text|json]
claude-code gateway ultra-rotate [--tier standard|deep|frontier] [--no-databricks]
  [--no-offset-gemini] [--gemini-api] [--dry-run] [--format text|json]
claude-code vault overlay <--get|--set|--rm> <providers|models|routing> [JSON]
claude-code databricks profiles | check [-p P] [--refresh] | login [-p P] [--remote H] | import [<file>] [--apply]
claude-code databricks env [-p P] [--auth m2m|oauth] [--exec -- <args...>] | credential --host <url>
claude-code doctor credentials
claude-code doctor model-windows
claude-code doctor smoke [--timeout 45m]
```

`gateway probe` calls one model once on its `ai-gateway` cell and once on the paired workspace's `databricks`
serving cell (one request of at most 1024 tokens per side) and prints them side by side: reachable (a 2xx answer),
HTTP status, connection setup (`connect_ms`), time to first byte and total latency from the ready connection, and
whether the body decodes with the wire's codec (`reach.ProbeReport`, schema 1). It stores nothing itself: no
`reach.db`, quota or ledger row, and it reads listings from cache only. It acquires the credential through the usual
path (`internal/provider/auth`), which may cache a minted token in the vault. Findings exit 0; `--wire` forces one
wire on both sides, and without it a model no listing names is shown as `not listed` and is not called. `--auth`
selects the same exact principal on both surfaces; the default is the workspace's first principal (normally M2M).
`decodes` also requires inference output and rejects response-level failures, so a 2xx status alone is insufficient.
