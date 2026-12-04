---
when: changing provider registry, model aliases, routing, or catalogs
paths:
  - "internal/routing/providers/**"
  - "internal/routing/models/**"
  - "internal/routing/router/**"
  - "internal/routing/catalog/**"
  - "internal/agent/route*.go"
---
# Provider details

Catalog, schema, alias and routing mechanics for `rules/providers.md`.
Credentials and proxy specifics: `rules/credentials-proxy.md`.

## Naming

- **agent:** CLI doing the work: `claude`, `codex`, `copilot`, `opencode`, `gemini`.
- **provider:** endpoint platform: `anthropic`, `databricks`, `github`, `openai`, `google`, `magnitude`.
- **profile:** account on a provider, carrying billing; unique across providers, `[A-Za-z0-9_-]`; code never parses it.
- **auth:** `oauth` (user login), `m2m` (service principal), `pat`, `key`, `cli` (agent's own login), `none`.
- **model:** `--model` accepts alias (`opus`), version (`opus-5-5`), full wire id or bare served name
  (`gpt-6-1-terra`). Ids are built per provider from the canonical form: `opus-5-5` → `claude-opus-5-5`,
  `databricks-claude-opus-5-5`, `system.ai.claude-opus-5-5` (the last is never routed; see Gateway-only below).
- **proxy · router:** loopback daemon (`gateway proxy`) · agent + model pick (`gateway`);
  `gateway` names the verb namespace only.
- **wire:** `providers.WireFor`: Claude → `anthropic`, Responses-only → `responses`, else `openai`;
  Databricks is `serving`; `ai-gateway` is refused; never route to Unity AI Gateway.
- **default · agent record:** harness pick when nothing is set · user's choice, one vault record per agent
  (profile, model, effort, context, account, aliases; `vault ls` AGENT table, `configure` agent pages).
  No profile = off; claude always on. Read from vault, never inherited env; no last-used profile exists.
- **label:** `<agent> → <provider>·<profile>/<model>`, e.g. `copilot → databricks·dev/databricks-claude-opus-5-5`.
- **vault secret name:** tree path flattened, stopping at auth; a profile named after its provider is written once
  (`DATABRICKS_PROD_OAUTH`, `ANTHROPIC_KEY`).
- **vendor-read env:** `ANTHROPIC_*`, `CLAUDE_CODE_*`, `COPILOT_*`: exported only at launch, never renamed;
  exported `CLAUDE_PROFILE` marks the session, not a setting: it applies only to the interactive session's own launch,
  status line, preflight and hooks, never to dispatched children.
- **retired words:** vendor (→ agent); router for daemon (→ proxy); leg (→ dispatch); preference, saved override
  (→ agent record). Entries in `internal/assets/review/source/retired_words.json` get a
  `claude-code review simplify` advisory.

### Provider catalog

| Provider | Profiles | Auth | Secret |
| --- | --- | --- | --- |
| anthropic | `ultra` · `anthropic` | `cli` · `key` | optional `CLAUDE_CODE_OAUTH_TOKEN` · `ANTHROPIC_KEY` |
| databricks | `dev`, `qa`, `prod` · service principals | `oauth` · `m2m` | see below |
| github | `copilot` (own login), row per username | `cli` (gh / `copilot login`) | optional `COPILOT_GITHUB_TOKEN` |
| openai | `chatgpt` · `openai` | `cli` · `key` | none · `OPENAI_KEY` |
| google | `antigravity` | `cli` | none |
| magnitude | `local` · remote profiles you add | `key` | none locally · `MAGNITUDE_<PROFILE>_KEY` remotely |

Databricks secrets: `DATABRICKS_<PROFILE>_OAUTH` · `DATABRICKS_<PROFILE>_M2M`.
`COPILOT_GITHUB_TOKEN` beats gh's active account. Magnitude `local` is 127.0.0.1:10100, chat only,
with `echo local` as its key command.

A remote Magnitude server (e.g. over Tailscale): `claude-code configure provider <name> provider=magnitude
base_url=<url>/inference/v1 routes.anthropic=<url>/inference/anthropic [--dry-run]` seeds a row from `local` (no
`last_resort`, which needs loopback), then `claude-code vault set MAGNITUDE_<NAME>_KEY`. `provider=` only names a new
profile; an existing one cannot change provider.

opencode's go/zen accounts stay outside the tree for now (`OPENCODE_API_KEY`). A Claude subscription keeps Remote
Control; API keys pay per token. For headless Max, configure mints `claude setup-token` into vault
`CLAUDE_CODE_OAUTH_TOKEN`.

## Providers

### Schema and discovery

- **Rows:** built-ins: `internal/assets/providers/defaults.json` (provider-keyed). Vault provider overlay
  (rows from `configure github|databricks`) replaces a built-in **by name**; `null` removes it.
  A profile sets `protocol` (`anthropic|openai|responses|gemini`), `base_url`, extra `routes`, `auth` (may set its
  own header), model aliases and upstream `headers`; registry sets `default` and a proxy-using `fallback` ladder.
  Claude alias pins steer each profile's alias; an unpinned Databricks alias uses Claude Code's id, mapped by proxy.
- **Vault:** `state/vault.db` holds custom launch env, provider/agent overlays and `key_command` as one JSON
  document, plus sealed secrets. An env value may name `@secret` for that vault secret. Agent records carry route
  objects (`provider`, `profile`), model, effort and alias pins. Verbs: `claude-code vault -h`.
- **Discovery:** preview is CLI default; `/discover-models` applies by default. `--apply` appends to sealed records
  scoped by profile, routes, spelling and account; keeps aliases, pins and legacy menu; missing entries stay saved.
  Saved choices feed configure/agent pickers and routed OpenCode catalogs; Codex takes Responses entries only.
  Copilot needs explicit profile login and saves additions as history only (picker uses live catalog).
- **Proof:** a listing proves neither inference access, tool support nor current availability.
  Verify with a real `claude-code agents dispatch`, never `curl`.
- **Dropped ids:** `models discover --drop <id>[,<id>] --apply` removes and blocks re-adding; `--undrop` reverses.
  Only explicit 400 `This endpoint <id> is deprecated` drops automatically (`--apply`/`--verify` probes or proxy
  on real response). Pickers, auto and `opencode catalog sync` skip dropped ids; `catalog add` refuses them.
- **Gateway-only:** never route to Unity AI Gateway. A 403 `... available only via Unity Gateway` (discovery probe
  or real proxy answer) marks the id `gateway` in its picker record. Every menu, pool and picker (including
  `configure vscode --models`) hides it like a drop. Proxy answers that first 403 with its own refusal
  `... served only via Unity AI Gateway, which the harness never routes to`; upstream body is not passed through.
  Later requests get the same refusal before any upstream call. Refusal is final (no failover, sibling or retry)
  in proxy and one-shot path; both also refuse any `/ai-gateway` or `system.ai.*` path, id or redirect.
  A legacy `gateway-only` drop counts as a mark; proxy started before this change keeps old routing until
  `claude-code gateway proxy --restart`. Hand `--drop` wins (`internal/proxy/server/deprecated.go`,
  `catalog.RecordGateway`).
- **Probe verdicts:** `models discover --apply|--verify`, `databricks check`, `opencode catalog sync --verify`:
  `ok`, `deprecated`, `fail`, `transient`, `missing`, `broken` (2xx stream with no content, no terminator or an
  error frame; never auto-dropped). `databricks check` sends one `max_tokens=1` message, never waits out a 429.

## Routing precedence

Inspect first hop/model: `claude-code gateway resolve <agent> [--model m] [--profile p] [--overlay '{...}']
[--all-profiles [--live]]`.

- **One interface:** flags (`--profile`, `--model`, `--user`, `--fallback`, `--host`, `--remote`), `COWORKER_OVERLAY`,
  waves, coworker specs, `configure` menus and agent records normalise into one overlay. Its route is one unit,
  taken whole from one source; launch, preflight, labels and `ran on` read it.
- **Model string:** plain model id, alias or `auto` only; profile/provider travels as route (overlay
  `{"provider":"databricks","profile":"qa"}`, `--profile`, `--provider` or record). A prefixed value like `dev:opus`
  is refused at every input, naming that overlay form. `auto` rotates models only, never route.
  Every Claude alias resolves on session's own profile: cross-profile alias pin is ignored with a note.
- **Model order:** `--model` > external agent shell `<AGENT>_MODEL` > record `model`.
  `<agent> profile` writes the record.
- **Profile order:** route whole from first source naming any of it: `--profile` or overlay `profile` (provider
  from that row, never session) > overlay `provider`, then `account` > session profile (with its model for agent)
  > record profile or account > registry default > agent's own sign-in row.
  Overlay `{"provider":"databricks","profile":"auto"}` or pool pin picks pool before these (first valid workspace
  in vault order dev, prod, qa; least-busy under `auto`). A record on agent's own sign-in row (copilot's GitHub,
  gemini's Google) skips session.
- **Typed model checks:** absent from fresh listing = refused under any fallback, nearest ids named;
  no fresh listing = unverified. Unknown id on own-login/custom row with no listing/snapshot is noted, not refused.
  Runtime-gone model is refused under any fallback; GitHub login's model checked against Copilot catalog snapshot.
- **Spelling:** Databricks `databricks-<canonical>` (bare id gains prefix only when workspace serves it);
  Anthropic bare; GitHub, ChatGPT and agy dotted. Claude 5+ defaults to 1M; `[1m]` only for opus/sonnet 4.x.
- **Pool table:** `claude-code gateway resolve all --model auto --all-profiles [--task <brief>]` peeks every
  rotation row × agent × tier without moving rotation history; claude has no rows (`auto` runs brief's tier model
  on its one profile). `gateway resolve options [--provider p]` lists every agent × row ready now from stored
  facts (no network), each not-ready row with reason.
- **Labels:** `ran on` names what served, each fallback hop included; dispatch/session-start labels share resolver.

### Fallback

`AGENT_ERROR_FALLBACK`, `--fallback`, overlay `fallback`: `none` | `pin` | `agents` | `all`
(`1`/`true`/`yes` = `all`). Unset = `agents` for a bare top-level ask (`router.BareFallback`);
a dispatched child or overlay-confined ask keeps `none`. `pin` = requested route > agent record > record `fallback`
> stop. Set with `configure agents <agent> profile=<p> model=<m> fallback=<p>` (empty clears).
Further tier fallback and refusal recovery: `skills/subagent-workflows/references/agent-runtime.md` → Model precedence.

## Model selection

Name alias (`opus`/`sonnet`/`haiku`/`fable`), never concrete id: `defaults.json` + vault overlay map it per provider.
`Tier: frontier` is `fable`; a row with no `fable` runs its `opus` (`routeModel`, noted). Local rows have none.

- **Databricks alias:** first bucket member (`internal/assets/router/table.json` → `databricks`) agent can run and,
  with fresh listing, workspace lists READY. Explicit `--model`, overlay `model`, record model outrank bucket.
- **GPT aliases:** `sol`, `astra`, `terra`, `luna` = highest version listing serves READY
  (`6.1` = `6-1` < `6.2` < `7`); no listing/member falls back to today's id. Concrete id stays that id.
- **Which alias:** by job: `skills/subagent-workflows/SKILL.md` → Leaf types (R6, R24); `opus` for architecture and
  max-reasoning research; planning inherits session model (`agents/Plan.md`); carried `gemini` ask for sweeps
  beyond a session window (1M tokens).

## Tier classifier order

`routing.classifier` (vault overlay `providers` → `routing`, e.g. `["jev","fast"]`) orders `TierClassifier`
backends: `jev` (local fine-tuned `/v1/systemone`, 3 s), `fast` (first ready `fast`-tier direct-HTTP model via
`OneShotHTTP`, 2 s), `local` (local `options.last_resort` open-weight helper, 4 s). Unset (`nil`) defaults to
`["jev","fast"]`; `[]` disables classifiers (keywords only). Backends run in listed order until valid tier;
keywords always decide last. Unknown/repeated names fail validation (retired `"haiku"` tolerated).

Untyped dispatches spread tokens across ready `(profile, model)` tier slots (`internal/agent/tierpool.go`) by lowest
live+pending load then shared per-tier LRU (`route-auto.json`), running `pi` on proxy-routed profiles and native
CLI on Anthropic and OAuth logins. `--pool` (overlay `pool`, default `routing.pool`, else `claude`) selects:

| Pool | Slots |
| --- | --- |
| `claude` | Claude across Anthropic + Databricks |
| `native` | Claude, non-`gpt-oss` GPT, Gemini |
| `hybrid` | OpenCode, Copilot on native runners |
| `databricks` | All ready Databricks workspace slots across model families |
| `auto` | Every ready slot |

`--agent <name>` pins a single agent (still rotates ready profiles). `routing.modelRoutes` scopes profiles
(`provider:auto` expands dynamically to every ready profile of that provider).

## Served-aware Databricks routing

`configure routing` → `servedAware` (off by default) checks codex, copilot and opencode picks against cached listing
(`state/harness/preflight/served-<profile>.json`, 24h). Off, cold or stale reads as static menu; routing never touches
network. Auto pools and cold/empty listings: `skills/subagent-workflows/references/agent-runtime.md` → Model precedence.

- **Preflight:** refuses unlisted name (cold listing: skipped with note); needs token covering run timeout plus
  2 minutes unless keepalive or SP mint just renewed it. Never blocks launch over 30 seconds.
- **Refresh:** `make install`, `doctor --refresh`, `models preflight --live`; when on, also `<agent> profile`,
  `configure` exit and detached session-start refresh (also runs daily learn steps).
- **A swap ignores alias:** non-READY alias-derived pick becomes first READY entry in menu order, so sonnet can
  land on opus; menu order controls. Typed/record model not READY is never swapped: skipped
  (`<m> is not served on <p>`).
- **Live rescue:** codex `ENDPOINT_NOT_FOUND` marks model unserved for 1h and retries once on next READY Responses
  model; exact `--model` never retries.
- **Capability, quota:** fresh listing's `api_types` decide codex capability (Grok stays out). OpenCode own-plan
  usage limit fails fast as `quota`, holding `opencode·go` until reported reset.
- **VS Code:** Databricks chat-model extension lists models from `configure vscode --models` (cached listing,
  no network; gateway-only ids left out), calls through loopback proxy.
