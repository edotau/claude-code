---
scope: harness
when: changing provider registry, model aliases, routing, or catalogs
paths:
  - "internal/routing/providers/**"
  - "internal/routing/models/**"
  - "internal/routing/router/**"
  - "internal/routing/catalog/**"
  - "internal/agent/route*.go"
---
# Providers, Models, Routing

Core schema, naming and routing rules. Catalogs, aliases, precedence and fallback mechanics:
`docs/reference/providers-details.md`. Per-call overlay: `overlay.md`; Pi and carried asks: `agent.md` → Pi.
Rotation, tier fallback, refusal recovery and proxy routes: `skills/subagent-workflows/references/agent-runtime.md`.
Credentials, proxy and Databricks specifics: `credentials-proxy.md`.

## Naming

- **agent:** CLI (`claude`, `codex`, `copilot`, `opencode`, `gemini`); **provider:** endpoint platform
  (`anthropic`, `databricks`, `github`, `openai`, `google`, `magnitude`).
- **profile:** billing account, unique across providers, `[A-Za-z0-9_-]`; code never parses it.
- **auth:** `oauth`, `m2m`, `pat`, `key`, `cli` (own login), `none`.
- **proxy:** loopback daemon (`gateway proxy`); **router:** agent/model pick; `gateway` is the verb namespace.
- **wire:** `providers.WireFor`: Claude → `anthropic`, Responses-only → `responses`, else `openai`;
  Databricks is `serving`. `ai-gateway` is refused; never route to Unity AI Gateway.
- **agent record:** one vault record per agent; no profile = off, claude always on. Read from vault, never inherited
  env; no last-used profile. **default:** harness pick when nothing is set.
- Vendor-read env is exported only at launch, never renamed; `CLAUDE_PROFILE` marks session, not a setting, and applies only
  to the interactive session's own launch, status line, preflight and hooks; dispatched children never read it.
- Labels: `<agent> → <provider>·<profile>/<model>`; secret names flatten the tree through auth,
  writing provider-named profiles once (`ANTHROPIC_KEY`).

Full naming, retired-word advisories, provider/profile/auth/secret catalog and remote Magnitude setup:
`docs/reference/providers-details.md` → Naming.

## Providers

```bash
claude-code doctor                               # binaries, providers, credentials and proxy
claude-code vault ls providers [name]            # provider rows and credential state
claude-code configure provider --all [<profile>] # sign-in checks; --check requires all to pass
claude-code --profile <profile>                  # one launch; stored default: configure agents claude profile=<p>
claude-code models discover [--profile <p>]      # preview; --apply saves; models -h: --pin, --live
claude-code models learn                         # router/fit.json; 14-day shadow, then auto reorders
```

Built-ins: `internal/assets/providers/defaults.json`; vault overlay replaces rows **by name**, `null` removes.
Profiles set `protocol` (`anthropic|openai|responses|gemini`), `base_url`, `routes`, `auth` (optional header),
aliases and upstream `headers`. Registry sets `default` and proxy-using `fallback` ladder. An existing profile
cannot change provider. `state/vault.db` stores custom launch env, provider/agent overlays, `key_command` and sealed
secrets; env can name `@secret`. Agent records hold route (`provider`, `profile`), model, effort and alias pins.

A listing proves neither inference access, tool support nor availability; prove routes with real
`claude-code agents dispatch`, never `curl`. CLI discovery previews; `/discover-models` applies by default.
Apply preserves aliases, pins, legacy menu and missing saved entries; Codex needs Responses entries;
Copilot requires explicit profile login, saves history only and uses its live catalog.

Dropped ids are excluded from pickers/auto/catalog sync; catalog add refuses them. Explicit drop/undrop is reversible;
only a 400 `This endpoint <id> is deprecated` auto-drops. Broken 2xx streams never auto-drop.
Gateway-only ids are hidden everywhere; Unity Gateway 403 becomes a final harness refusal, no retry/failover/sibling.
Proxy and one-shot path refuse `/ai-gateway` and `system.ai.*` paths, ids and redirects. A hand drop wins.
Old proxies need `claude-code gateway proxy --restart`. Probe and catalog mechanics:
`docs/reference/providers-details.md` → Providers.

## Routing precedence

Inspect: `claude-code gateway resolve <agent> [--model m] [--profile p] [--overlay '{...}']
[--all-profiles [--live]]`.

Flags, env overlay, waves, specs, configure and records normalise to one overlay. Take the route whole from one
source; launch, preflight, labels and `ran on` share it. Model is plain id, alias or `auto`, never `dev:opus`;
profile/provider belongs in the route. `auto` rotates models, never route. Claude aliases use session's own profile;
cross-profile pins are ignored with a note.

- Model: `--model` > external agent shell `<AGENT>_MODEL` > record model.
- Route: `--profile` / overlay profile (provider from row, never session) > overlay provider, then account >
  session profile + agent model > record profile/account > registry default > own sign-in row.
  Provider-auto/pool pins pick pool first; own-sign-in records skip session.
- Fresh listing absent id or runtime-gone id: refused under any fallback, nearest ids named. No fresh listing:
  unverified; unknown own-login/custom id with no listing/snapshot: note, not refusal.
- Databricks uses `databricks-<canonical>` (bare prefix only if served); Anthropic bare; GitHub/ChatGPT/agy dotted.
  Claude 5+ defaults to 1M; `[1m]` only opus/sonnet 4.x.
- `ran on` reports each serving hop. Resolution/pool peeks do not move rotation history.

Full routing order and pool commands: `docs/reference/providers-details.md` → Routing precedence.

### Fallback

`AGENT_ERROR_FALLBACK`, `--fallback`, overlay: `none|pin|agents|all`; `1/true/yes` = `all`.
Unset bare top-level ask = `agents`; child/overlay-confined ask = `none`.
`pin`: requested route > agent record > record fallback > stop.
Configuration: `docs/reference/providers-details.md` → Fallback.

## Model selection

Name aliases (`opus`/`sonnet`/`haiku`/`fable`), never concrete ids; defaults + vault overlay map per provider.
`Tier: frontier` = `fable`; absent `fable` uses `opus` with a note (`routeModel`); local rows have none.
Explicit model/overlay/record outrank Databricks buckets. Concrete GPT ids stay fixed; GPT aliases choose highest
READY version. Job choice: `skills/subagent-workflows/SKILL.md` → Leaf types (R6, R24); `opus` for architecture and
max-reasoning research, planning inherits session model. Carried `gemini` sweeps beyond session window (1M tokens).
Alias tables and listing behavior: `docs/reference/providers-details.md` → Model selection.

## Tier classifier order

`routing.classifier` orders backends until a valid tier; keywords last. Default `["jev","fast"]`; `[]` means
keywords only. Unknown/repeated names fail validation; retired `"haiku"` tolerated.
Untyped dispatch spreads ready tier slots by lowest live+pending load then per-tier LRU. Pi runs proxy routes;
native CLI runs Anthropic/OAuth. `--pool` / overlay pool > `routing.pool` > `claude`; pools: `claude`, `native`,
`hybrid`, `databricks`, `auto`. `--agent` pins agent, still rotates profiles; `routing.modelRoutes` scopes profiles.
Backend timeouts, pool membership and expansion: `docs/reference/providers-details.md` → Tier classifier order.

## Served-aware Databricks routing

`servedAware` is off by default; cached listing lasts 24h. Off/cold/stale = static menu; routing never uses network.
Preflight refuses unlisted models (cold = note), requires timeout +2m token life unless renewed, waits at most 30s.
Only alias-derived non-READY picks swap to first READY menu entry; typed/record picks never swap.
Codex endpoint-not-found retries once on next READY Responses model, never for exact `--model`.
Fresh `api_types` govern Codex capability (no Grok); OpenCode own-plan quota holds until reset.
Refresh, rescue and VS Code mechanics: `docs/reference/providers-details.md` → Served-aware Databricks routing.
