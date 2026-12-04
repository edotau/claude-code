---
when: inspecting proxy env, gemini routes, session tokens, advisor, Jev, proxy teams, catalog sync, Databricks API/cost
paths:
  - "internal/proxy/**"
  - "internal/assets/proxy/teams.json"
  - "internal/routing/databricks/**"
  - "internal/dev/databricks/**"
  - "internal/platform/vault/**"
  - "internal/agent/env*.go"
  - "internal/agent/proxyroute.go"
  - "internal/agent/remote.go"
  - "internal/routing/jev/**"
  - "internal/platform/proc/envscrub.go"
  - "internal/remote/egress/**"
---
# Proxy and Databricks reference

Deep mechanics and schemas split out of `rules/credentials-proxy.md` (which keeps the always-relevant
invariants). Task-first Databricks how-to: `skills/dbx-expert/SKILL.md`.

## Environment overrides

Read from process env (set in the shell or the vault's `env`; not pins):

| Name | Effect |
| --- | --- |
| `HARNESS_KEEP_ENV` | names an agent CLI child keeps; codex, copilot, gemini, opencode otherwise drop every inherited `*_KEY`, `*_TOKEN`, `*_SECRET`, `*_PASSWORD`, `*_CREDENTIALS` but their own login (launch values added after) |
| `COWORKER_OVERLAY` | dispatch document (`rules/overlay.md`) |
| `AGENT_ERROR_FALLBACK` | process env beats vault env; values: `rules/providers.md` → Routing precedence → Fallback |
| `HARNESS_KEYRING=off` | skip the OS keyring when finding the vault key |
| `HARNESS_HEADERS` | `Name: value` lines, ≤ 4 KiB, added upstream; invalid lines dropped; auth, attribution and framing headers cannot be overridden |
| `HARNESS_EGRESS_HOST` | set by `--remote <h>`; workspace requests leave through that ssh host |
| `HARNESS_REMOTE_BIN` | the remote `claude-code` binary for `--host` runs |
| `CLAUDE_REMOTE_HOST` | comma list; the first is what `--host auto`/`--remote auto` name (`docs/reference/network.md`) |
| `HARNESS_MODEL_CACHE_TTL` | Go duration a discovery snapshot stays fresh for launches and copilot (`24h`) |
| `HARNESS_USAGE_CACHE_TTL` · `HARNESS_USAGE_WARN_PCT` | usage fetch freshness, s (60; 0 = refetch) · quota warn %, `(0,100]` (80) |
| `CLAUDE_RECALL_SEMANTIC=0` | memory recall ranks by keyword only |
| `OPENCODE_DB` | opencode's database: a name under its data dir, an absolute path, or `:memory:` |
| `DATABRICKS_CONFIG_FILE` | Databricks CLI config file (`~/.databrickscfg`) |
| `CLAUDE_WL_PASTE_PROXY` | `wl-paste` proxy: `0` off, `1` intercept, `reject`; unset = automatic |
| `JEV_SERVE` | `latest`: a finished Jev training job serves its newest kept pass; a kept pass name or path: what a bare `gateway jev --serve` serves, and no auto-switch; unset = serve by hand |

## Gemini routes

The `all` row (serving endpoints only): `rules/credentials-proxy.md` → Databricks routes (key rule).

| Agent | Route |
| --- | --- |
| gemini on Databricks | CLI `agy` uses the proxy's `genai` wire (`/p/<profile>/gemini`) for Gemini models and `openai` wire (`/p/<profile>/openai`) for other chat models (the proxy strips `reasoning_effort` on Databricks Gemini chat completions). `responses_only` models are refused (use codex/copilot/opencode) |
| `gemini vscode` switch | Per-window env switch: `claude-code gemini vscode --profile <p>` opens a Databricks window on the `openai` wire listing all ready chat models (Gemini + non-Gemini minus picker drops and failed probes; pass `--wire gemini` for native `genai`, `--app antigravity` for Antigravity IDE); bare `claude-code gemini vscode` restores Google first-party login. `claude-code gemini vscode --status [--format json]` reports live IDE, proxy, Google login, and profile readiness |
| gemini, no `--profile` | Typed `databricks-*` → session Databricks row; Gemini model → Google login (unless `GEMINI_PROFILE` pin holds); unprefixed `claude-*` or `gpt-oss-120b` follows the active profile (profile picks backend, never model name) |
| gemini on Google | Catalog id + effort (`internal/assets/models/catalog.json` `efforts`; unlisted fails pre-launch); `--autonomous` dropped; sign in via `agy`; usage read from `agy -p /usage` (10 min cache; <15% warns, 0% held until reset) |

## Session tokens

| Topic | Rule |
| --- | --- |
| Lifetime | Signed (not stored) from router secret + config dir; ends at process exit, 1 y expiry, or `CLAUDE_CODE_ROUTER_SECRET` rotation (refuses live tokens once) |
| Refusal | Proxy-issued 401 sets `X-Claude-Code-Proxy-Refusal: session-refused`; `resolve --proxy` and headless runs re-mint once without marking the provider |
| Fence & legacy | Carries the launch confinement fence (scoped proxies never widen it). Pre-stateless `sessions.json` entries stay read-only while present |

## Advisor bridge and Jev

| Topic | Rule |
| --- | --- |
| Advisor bridge | On a Databricks Anthropic route the advisor server tool (`advisor_20260301`, e.g. `advisorModel: fable`) becomes a client tool, and the proxy adds the tool when the launcher marked the session (`X-Claude-Code-Advisor`) and Claude Code did not send it; the launcher sets `advisorModel` and the mark only on a proxied `--model fable` launch when a source is available, and launch removes a Fable `advisorModel` line from settings.json when no source is configured (backup kept; a hold never removes it; owner 2026-11-29): on a call the proxy asks the tool's model (default `claude-fable-5-2`) on the `anthropic` provider and returns the advice as the tool result (`internal/proxy/server/advisor.go`). The consultation sees a JSON-lines transcript plus the last 5 images or documents (no thinking, tools or betas), and runs only when that row is first-party and the token has no fence that omits it. The consultation uses the sealed subscription token first (unmetered: no spend cap, no ledger cost), then the `anthropic` API key when none is sealed or the subscription answers 401, 403 or 429; a source that answers 429 is held until Retry-After (else 30 s, at most 5 min; also in quota.json as `advisor:<source>`); with no source available the tool is not added; the `call=advisor` proxy.log line names `source=subscription\|apikey`. `max_uses` (default 3) counts every billed consultation; the API-key path checks the spend cap first and writes a ledger row; a failed consultation returns an error result and the turn goes on |
| Jev | `claude-code gateway jev` (flags: `-h`) runs the Open-Jev classifier; `--serve <checkpoint>\|latest` restores the old login item if the server stays down. A passing run is kept as `round<N>-pass-checkpoint-<tasks>` with a report recording its input contract; `latest` is the highest round on the contract the harness sends, and `--status` names it. `train-jev.sh` is a thin front for it; `doctor` has a `jev` row. `--iterate [MODEL [TEACHERS]]` (default `jev argon,astra`; MODEL is a checkpoint dir or a Hugging Face/Magnitude id resolved to a checkpoint built on it) runs the trainer dir's `iterate.sh` detached: harvest, fresh gold, judge votes and synth, train, `--rounds` times; log `<out>/job/iterate.log` |
| Decision route | `POST /p/<profile>/systemone` takes a System One request (`state`, `questions` of type `choice`, `score`, `noul`) and answers from Open-Jev; when Jev is off, down, timed out or rejects the request, the profile's Haiku answers in the same shape with self-reported probabilities (`metadata.method: llm_fallback`, `usage.output_tokens` > 0), and a request with images fails. That Haiku call is metered as an ordinary Messages call, and a request Jev rejects (4xx) also reaches Haiku. Pi's `models.json` points its built-in `typesafe` provider there, so a code-mode script calls `models.classify({provider: "typesafe", id: "jev-latest"}, {state, questions})`; the proxy log line names the backend (`jev` or `haiku`, `call=systemone`) |

## Proxy teams and scopes

Schema: `internal/proxy/proxyteam`; shipped rows: `internal/assets/proxy/teams.json`; vault overlay `proxy-teams`
replaces or adds rows by name. The default `shared` team takes unclaimed kinds; `phase` takes `group`, runs in its
owning wave/batch and falls back to `shared`. Standing proxies: `docs/reference/network.md`.

| Key | Values |
| --- | --- |
| `name` | unique; a scope is `<team>@<id>` (ids: lower-case letters, digits, `.`, `_`, `-`) |
| `kinds` | `interactive`, `single`, `lane`, `nested`, `carried`, `group`, `memory`; a dispatch takes the first true of group, memory, carried, nested, lane, else `single` |
| `host`/`lifetime` | paired one to one: `daemon`/`shared` (`proxy.json`), `phase`/`phase` (in-process in its owner), `detached`/`standing` (standing scoped process), `ask`/`ask` (in one ask; unused) |
| `reserved` | proxies kept for the team; a detached slot is `fnv32(dispatch id) % reserved` |
| `borrow` | `never` (no other team's work goes there), `idle` (overflow only at in-flight 0), `any` |
| `fallback` | team names in order; a dispatch's route list is its team, its fallback, then every shared team, once |
| `default` | exactly one team; it takes every kind no team claims |
| validation | rejects unknown values, duplicate names or kind claims, anything but one default and one shared team, mismatched host/lifetime, and unknown, self or cyclic fallbacks; `gateway proxy --status` reports invalid config and fails install. Runtime keeps the last clean config (`state/harness/proxy/teams.last-good.json`, saved on each clean load), else the embedded one; doctor names it. A scope record sits in `state/harness/proxy/scopes/<team>@<id>.json` while its proxy serves |

## Sync the Databricks model menu

```bash
claude-code opencode catalog sync --profile <p> [--dry-run|--apply] [--refresh] [--verify]
claude-code opencode catalog check --profile <p> --all
```

| Topic | Rule |
| --- | --- |
| Scope | Databricks Serving Endpoints only; `--profile` is required. Launches consume the menu without syncing. The menu is shared across profiles: OpenCode uses all entries, Codex the Responses ones. Relaunch the CLI after applying; confirm access with `check --all` |
| Modes | The default previews from the authenticated cache, discovering on a miss; `--refresh` forces discovery; `--verify` probes eligible entries; `--apply` saves the snapshot and adds non-failures. Preview saves nothing; a discovery or auth failure saves nothing |
| Identity | Every sync validates the identity (SCIM `Me`), which proves identity, not endpoint permissions |
| Cache | Discovery and probe results are encrypted vault `cache` records (`vault ls cache`) keyed by profile, workspace, routes and identity, with no TTL (use `--refresh`) and no token or raw error inside; a locked vault fails closed |
| Additions | READY chat endpoints with `databricks-` names, appended after existing entries. Existing order, labels and Responses flags are kept and nothing is removed. A failed probe, cached ones included, blocks an addition; a listing-only entry may be added as unverified |
| Verify | Success proves the endpoint accepts the request and tool definitions and streams cleanly, not that a tool call or answer is right. Routes stay under the workspace's `/serving-endpoints`. After a manual check, `catalog add --responses` can select Responses |

## Databricks read-only API and cost

Cost commands: `skills/dbx-expert/SKILL.md` → Cost.

| Topic | Rule |
| --- | --- |
| `databricks api` | `claude-code databricks api <path> --profile <p> [--user]` is an authenticated GET, so no one reaches for `curl` with a token. Databricks profiles only; the path must be plain (no scheme, host, escapes, `..` or `//`; a query holds only letters, digits and `_=&.,-`); no redirect is followed, body capped at 8 MiB, the token is never printed; 429/502/503/504 retry up to 3 times. Allowed prefixes and segment counts: `internal/dev/databricks/api.go` (a refusal names them). The serving-endpoints listing includes each creator's address: do not paste its output off the machine |
| Cost keys | Per Databricks profile (others are refused), USD per million tokens; `warehouse_id` is 1–64 letters/digits, empty clears it; `options.prices={}` clears the table; rates must be finite and nonnegative. `claude-code usage --cost --days 7` estimates local ledger tokens × profile prices, counting 1-hour cache writes as writes; it is not an invoice. There is no system-table billing report: never request grants; use paired SPs for Databricks needs |
| Ledger | Each metered row of `state/usage/ledger.jsonl` carries `first_ms`, `total_ms` and `cost_usd` for the attempt that served; `cost_usd` uses the profile's `options.prices`, else the Databricks list price, else 0 |
| Route weights | The pick scores price, headroom and latency (default 0.4, 0.4, 0.2; `configure routing weights.price=<0-1>` and `weights.latency=<0-1>`, headroom is the remainder). Latency comes from the ledger's first-byte times over 7 days; with none it drops out and the other two are rescaled |
| Spend cap | `configure routing spendCap.sessionUSD=<usd>` and `spendCap.dayUSD=<usd>` cap metered USD per session and per local day (off until set; empty clears). At a cap the proxy drops metered rows and tries unmetered `cli` subscription rows; with none left it refuses 402 `billing_error` with `X-Claude-Code-Proxy-Refusal: spend-cap`. Subscription rows and `count_tokens` are unaffected; a request with no session id is held only by the day cap. A ledger read error fails open. Costs land after calls, so in-flight requests can overshoot. Doctor reports caps and today's spend |
| Gemini built-in tools | `configure provider <p> options.google_tools=url,code` records the built-ins a Databricks row serves, from a probe (`search\|url\|code`; empty clears). Unset = unprobed: preflight prints one warning (`gemini: google tools unprobed on <row>; sent as asked`), then the proxy sends what the caller asked and the upstream answers. Chat routes strip and ignore the Google tools header. Search is refused when cross-region processing is disabled; web search stays Tavily (`internal/proxy/server/websearch.go`) |
