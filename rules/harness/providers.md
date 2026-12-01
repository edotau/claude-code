---
when: changing provider registry, model aliases, routing, or catalogs
paths:
  - "internal/routing/providers/**"
  - "internal/routing/models/**"
  - "internal/routing/router/**"
  - "internal/routing/catalog/**"
  - "internal/agent/route*.go"
---
# Providers, Models, Routing

Provider schema, naming, route precedence and model selection. Elsewhere: per-call overlay, Pi wires and carried
asks (`agent.md` → Overlay, Pi); `auto`, rotation, tier fallback, refusal recovery and proxy route order
(`skills/subagent-workflows/references/agent-runtime.md` → Model precedence, Proxy routes). Credentials, the proxy
and Databricks specifics: `credentials-proxy.md`.

## Naming

| Term | Meaning |
| --- | --- |
| agent | the CLI doing the work: `claude` `codex` `copilot` `opencode` `gemini` |
| provider | the platform hosting the endpoint: `anthropic` `databricks` `github` `openai` `google` `magnitude` |
| profile | an account on a provider; carries billing; unique across providers, `[A-Za-z0-9_-]`; code never parses it |
| auth | `oauth` (user login), `m2m` (service principal), `pat`, `key`, `cli` (the agent's own login), `none` |
| model | what `--model` takes: alias (`opus`), version (`opus-5-5`), full wire id, or bare served name (`gpt-6-1-terra`); ids are built per provider from the canonical form (`opus-5-5` → `claude-opus-5-5`, `databricks-claude-opus-5-5`, `system.ai.claude-opus-5-5`) |
| proxy · router | the loopback daemon (`gateway proxy`) · the agent + model pick (`gateway`); `gateway` names the verb namespace only |
| wire | `providers.WireFor`: Claude → `anthropic`, Responses-only → `responses`, else `openai`; Databricks is `serving`; `ai-gateway` is refused and the harness never routes to Unity AI Gateway (Gateway-only row below) |
| default · agent record | what the harness picks when nothing is set · the user's choice, one vault record per agent (profile, model, effort, context, account, aliases; `vault ls` AGENT table, `configure` agent pages). No profile = off; claude is always on. Read from the vault, never inherited env; no last-used profile exists |
| label | `<agent> → <provider>·<profile>/<model>`, e.g. `copilot → databricks·dev/databricks-claude-opus-5-5` |
| vault secret name | the tree path flattened, stopping at auth; a profile named after its provider is written once (`DATABRICKS_PROD_OAUTH`, `ANTHROPIC_KEY`) |
| vendor-read env | `ANTHROPIC_*`, `CLAUDE_CODE_*`, `COPILOT_*`: exported only at launch, never renamed; exported `CLAUDE_PROFILE` marks the session, it is not a setting |
| retired words | vendor (→ agent); router for the daemon (→ proxy); leg (→ dispatch); preference, saved override (→ agent record). Those listed in `internal/assets/review/source/retired_words.json` get a `claude-code review simplify` advisory |

| Provider | Profiles | Auth | Secret |
| --- | --- | --- | --- |
| anthropic | `ultra` · `anthropic` | `cli` · `key` | `CLAUDE_CODE_OAUTH_TOKEN` (optional, headless Max) · `ANTHROPIC_KEY` |
| databricks | `dev`, `qa`, `prod` · service principals | `oauth` · `m2m` | `DATABRICKS_<PROFILE>_OAUTH` · `DATABRICKS_<PROFILE>_M2M` |
| github | `copilot` (own login), one row per GitHub username | `cli` (gh / `copilot login`) | `COPILOT_GITHUB_TOKEN` (optional; beats gh's active account) |
| openai | `chatgpt` · `openai` | `cli` · `key` | none · `OPENAI_KEY` |
| google | `antigravity` | `cli` | none |
| magnitude | `local` (127.0.0.1:10100, chat only) · remote profiles you add | `key` (`echo local` on `local`) | none on `local` · `MAGNITUDE_<PROFILE>_KEY` |

A remote Magnitude server (e.g. over Tailscale): `claude-code configure provider <name> provider=magnitude
base_url=<url>/inference/v1 routes.anthropic=<url>/inference/anthropic [--dry-run]` seeds a row from `local` (no
`last_resort`, which needs loopback), then `claude-code vault set MAGNITUDE_<NAME>_KEY`. `provider=` only names a new
profile; an existing one cannot change provider.

opencode's go/zen accounts stay outside the tree for now (`OPENCODE_API_KEY`). A Claude subscription keeps Remote
Control; API keys pay per token. For headless Max, configure mints `claude setup-token` into vault
`CLAUDE_CODE_OAUTH_TOKEN`.

## Providers

```bash
claude-code doctor                               # binaries, providers, credentials and proxy
claude-code vault ls providers [name]            # provider rows and credential state
claude-code configure provider --all [<profile>] # sign-in checks; --check requires all to pass
claude-code --profile <profile>                  # selects one launch; stored default: configure agents claude profile=<p>
claude-code models discover [--profile <p>]      # live preview; --apply saves; models -h: --pin, --live
claude-code models learn                         # router/fit.json; 14-day shadow, then auto reorders
```

| Topic | Rule |
| --- | --- |
| Rows | Built-ins: `internal/assets/providers/defaults.json` (provider-keyed). The vault's provider overlay (rows from `configure github\|databricks`) replaces a built-in **by name**; `null` removes it. A profile sets `protocol` (`anthropic\|openai\|responses\|gemini`), `base_url`, extra `routes`, `auth` (may set its own header), model aliases and upstream `headers`; the registry sets `default` and a `fallback` ladder (which uses the proxy). Claude alias pins steer each profile's alias; an unpinned Databricks alias uses Claude Code's id, mapped by the proxy |
| Vault | `state/vault.db` holds custom launch env, provider/agent overlays and `key_command` as one JSON document, plus sealed secrets. An env value may name `@secret` for the vault secret of that name. Agent records carry route objects (`provider`, `profile`), model, effort and alias pins. Verbs: `claude-code vault -h` |
| Discovery | Preview is the CLI default; `/discover-models` applies by default. `--apply` appends to sealed records scoped by profile, routes, spelling and account; keeps aliases, pins and the legacy menu; missing entries stay saved. Saved choices feed the configure and agent pickers and routed OpenCode catalogs; Codex takes Responses entries only. Copilot needs an explicit profile login and saves additions as history only (its picker uses the live catalog) |
| Proof | **A listing proves neither inference access, tool support nor current availability.** Verify a route with a real `claude-code agents ask`, never `curl` |
| Dropped ids | `models discover --drop <id>[,<id>] --apply` removes and blocks re-adding; `--undrop` reverses. Only an explicit 400 `This endpoint <id> is deprecated` drops automatically (`--apply`/`--verify` probes, or the proxy on a real response). Pickers, auto and `opencode catalog sync` skip dropped ids; `catalog add` refuses them |
| Gateway-only | The harness never routes to Unity AI Gateway. A 403 `... available only via Unity Gateway` (discovery probe or a real proxy answer) marks the id `gateway` in the picker record: every menu, pool and picker (including `configure vscode --models`) hides it like a drop, the proxy answers that first 403 with its own refusal `... served only via Unity AI Gateway, which the harness never routes to` (the upstream body is not passed through), and later requests get the same refusal before any upstream call. The refusal is final (no failover, sibling or retry) in the proxy and the one-shot path, which also refuse any `/ai-gateway` or `system.ai.*` path, id or redirect; a legacy `gateway-only` drop counts as a mark; a proxy started before this change keeps its old routing until `claude-code gateway proxy --restart`. A hand `--drop` wins (`internal/proxy/server/deprecated.go`, `catalog.RecordGateway`) |
| Probe verdicts | `models discover --apply\|--verify`, `databricks check`, `opencode catalog sync --verify`: `ok`, `deprecated`, `fail`, `transient`, `missing`, `broken` (2xx stream with no content, no terminator or an error frame; never auto-dropped). `databricks check` sends one `max_tokens=1` message and never waits out a 429 |

## Routing precedence

Inspect the first hop and model: `claude-code gateway resolve <agent> [--model m] [--profile p] [--overlay '{...}']
[--all-profiles [--live]]`.

| Rule | Detail |
| --- | --- |
| One interface | Flags (`--profile`, `--model`, `--user`, `--fallback`, `--host`, `--remote`), `COWORKER_OVERLAY`, waves, coworker specs, `configure` menus and agent records normalise into one overlay whose route is one unit, taken whole from one source; launch, preflight, labels and `ran on` read it |
| Model string | Only a plain model id, an alias or `auto`; the profile/provider travels as the route (overlay `{"provider":"databricks","profile":"qa"}`, `--profile`, `--provider` or the record). A prefixed value such as `dev:opus` is refused at every input, naming that overlay form. `auto` rotates models only, never the route. Every Claude alias resolves on the session's own profile: a cross-profile alias pin is ignored with a note |
| Model order | `--model` > an external agent's shell `<AGENT>_MODEL` > the record's `model`. `<agent> profile` writes the record |
| Profile order | Route whole from the first source naming any of it: `--profile` or overlay `profile` (provider from that row, never the session) > overlay `provider`, then `account` > the session profile (with its model for the agent) > the record's profile or account > the registry default > the agent's own sign-in row. Overlay `{"provider":"databricks","profile":"auto"}` or a pool pin picks the pool before these (first valid workspace in vault order dev, prod, qa; least-busy under `auto`); a record on the agent's own sign-in row (copilot's GitHub, gemini's Google) skips the session |
| Typed model checks | Absent from a fresh listing = refused under any fallback, nearest ids named; no fresh listing = unverified; an unknown id on an own-login or custom row with no listing or snapshot is noted, not refused. A runtime-gone model is refused under any fallback; a GitHub login's model is checked against its Copilot catalog snapshot |
| Spelling | Databricks `databricks-<canonical>` (a bare id gains the prefix only when the workspace serves it); Anthropic bare; GitHub, ChatGPT and agy dotted. Claude 5+ is 1M by default; `[1m]` only for opus/sonnet 4.x |
| Fallback | `AGENT_ERROR_FALLBACK`, `--fallback`, overlay `fallback`: `none` \| `pin` \| `agents` \| `all` (`1`/`true`/`yes` = `all`). Unset = `agents` for a bare top-level ask (`router.BareFallback`); a dispatched child or an overlay-confined ask keeps `none`. `pin` = requested route > agent record > record `fallback` > stop. Set with `configure agents <agent> profile=<p> model=<m> fallback=<p>` (empty clears) |
| Pool table | `claude-code gateway resolve all --model auto --all-profiles [--task <brief>]` peeks every rotation row × agent × tier without moving rotation history; claude has no rows (its `auto` runs the brief's tier model on its one profile); `gateway resolve options [--provider p]` lists every agent × row ready to run now from stored facts (no network), each not-ready row with its reason |
| Labels | `ran on` names what served, each fallback hop included; dispatch and session-start labels share the resolver |

## Model selection

Name the alias (`opus`/`sonnet`/`haiku`/`fable`), never a concrete id: `defaults.json` plus the vault overlay map
each alias per provider.
`Tier: frontier` is `fable`; a row with no `fable` model runs its `opus` model (`routeModel`, noted). Local rows have
none.

| Topic | Rule |
| --- | --- |
| Databricks alias | The first member of its bucket (`internal/assets/router/table.json` → `databricks`) the agent can run and, with a fresh listing, the workspace lists READY. Explicit `--model`, overlay `model` and record model outrank the bucket |
| GPT aliases | `sol`, `astra`, `terra`, `luna` = the highest version the row's listing serves READY (`6.1` = `6-1` < `6.2` < `7`); no listing or member falls back to today's id. A concrete id stays that id |
| Which alias | by job: `skills/subagent-workflows/SKILL.md` → Leaf types (R6, R24); `opus` for architecture and max-reasoning research, planning inherits the session model (`agents/Plan.md`), a carried `gemini` ask for sweeps beyond a session window (1M tokens) |

## Tier classifier order

`routing.classifier` (vault overlay `providers` → `routing`, e.g. `["jev","fast"]`) orders the `TierClassifier`
backends: `jev` (local fine-tuned `/v1/systemone`, 3 s), `fast` (first ready `fast`-tier direct-HTTP model via
`OneShotHTTP`, 2 s), `local` (local `options.last_resort` open-weight helper, 4 s). Unset (`nil`) defaults to
`["jev","fast"]`; `[]` disables classifiers (keywords only). Backends run in listed order until one returns a valid
tier; keywords always decide last. Unknown or repeated names fail validation (retired `"haiku"` is tolerated).

Untyped dispatches spread tokens across ready `(profile, model)` tier slots (`internal/agent/tierpool.go`) by lowest
live+pending load then shared per-tier LRU (`route-auto.json`), running `pi` on proxy-routed profiles and the native
CLI on Anthropic and OAuth logins. `--pool` (or overlay `pool`, default from `routing.pool`, else `claude`) selects the
tier pool — `claude` (Claude models across Anthropic + Databricks), `native` (Claude, non-`gpt-oss` GPT, Gemini),
`hybrid` (OpenCode, Copilot on native runners), `databricks` (all ready Databricks workspace slots across model
families), or `auto` (every ready slot). `--agent <name>` pins a single agent
(still rotating across its ready profiles). `routing.modelRoutes` scopes the profiles (`provider:auto` expands
dynamically to every ready profile of that provider).

## Served-aware Databricks routing

`configure routing` → `servedAware` (off by default) checks codex, copilot and opencode picks against the cached
listing (`state/harness/preflight/served-<profile>.json`, 24h). Off, cold or stale reads as the static menu; routing
never touches the network. Auto pools and cold or empty listings:
`skills/subagent-workflows/references/agent-runtime.md` → Model precedence.

| Topic | Rule |
| --- | --- |
| Preflight | Refuses an unlisted name (cold listing: skipped with a note); needs a token covering the run timeout plus 2 minutes, unless keepalive or an SP mint just renewed it. Never blocks a launch over 30 seconds |
| Refresh | `make install`, `doctor --refresh`, `models preflight --live`; when on, also `<agent> profile`, `configure` exit and a detached session-start refresh (which also runs the daily learn steps) |
| A swap ignores the alias | A non-READY alias-derived pick becomes the first READY entry in menu order, so sonnet can land on opus; menu order is the control. A typed or record model that is not READY is never swapped: it is skipped (`<m> is not served on <p>`) |
| Live rescue | A codex `ENDPOINT_NOT_FOUND` marks the model unserved for 1h and retries once on the next READY Responses model; an exact `--model` never retries |
| Capability, quota | A fresh listing's `api_types` decide whether codex can use a model (Grok stays out). An OpenCode own-plan usage limit fails fast as `quota`, holding `opencode·go` until its reported reset |
| VS Code | The Databricks chat-model extension lists models from `configure vscode --models` (cached listing, no network; gateway-only ids left out) and calls them through the loopback proxy |
