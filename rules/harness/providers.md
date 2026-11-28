---
paths:
  - "internal/routing/providers/**"
  - "internal/routing/models/**"
  - "internal/routing/router/**"
  - "internal/routing/databricks/**"
  - "internal/routing/catalog/**"
  - "internal/platform/vault/**"
  - "internal/proxy/**"
  - "internal/agent/route*.go"
---
# Providers, Models, Credentials

Provider schema, credentials, route precedence, the proxy and Databricks specifics. Elsewhere: per-call overlay
and the top-level dispatch default (`agent.md` → Overlay); `auto`, rotation, tier fallback and refusal recovery
(`agent.md` → Model precedence); proxy route order (`agent.md` → Proxy routes); pi wires and packages (`agent.md` →
pi); task-first Databricks how-to (`skills/dbx-expert/SKILL.md`). Secrets: CLAUDE.md hard rule 2.

## Naming

| Term | Meaning |
| --- | --- |
| agent | the CLI doing the work: `claude` `codex` `copilot` `opencode` `gemini` |
| provider | the platform hosting the endpoint: `anthropic` `databricks` `github` `openai` `google` `magnitude` |
| profile | an account on a provider; carries billing; unique across providers, `[A-Za-z0-9_-]`; code never parses it |
| auth | `oauth` (user login), `m2m` (service principal), `pat`, `key`, `cli` (the agent's own login), `none` |
| model | what `--model` takes: alias (`opus`), version (`opus-5-5`), full wire id, or bare served name (`gpt-6-1-terra`); ids are built per provider from the canonical form (`opus-5-5` → `claude-opus-5-5`, `databricks-claude-opus-5-5`, `system.ai.claude-opus-5-5`) |
| proxy · router | the loopback daemon (`gateway proxy`) · the agent + model pick (`gateway`); `gateway` names the verb namespace only |
| wire | `providers.WireFor`: Claude → `anthropic`, Responses-only → `responses`, else `openai`; Databricks is `serving`, `ai-gateway` is refused |
| default · agent record | what the harness picks when nothing is set · the user's choice, one vault record per agent (profile, model, effort, context, account, aliases; `vault ls` AGENT table, `configure` agent pages). No profile = off; claude is always on. Read from the vault, never inherited env; no last-used profile exists |
| label | `<agent> → <provider>·<profile>/<model>`, e.g. `copilot → databricks·dev/databricks-claude-opus-5-5` |
| vault secret name | the tree path flattened, stopping at auth; a profile named after its provider is written once (`DATABRICKS_PROD_OAUTH`, `ANTHROPIC_KEY`) |
| vendor-read env | `ANTHROPIC_*`, `CLAUDE_CODE_*`, `COPILOT_*`: exported only at launch, never renamed; exported `CLAUDE_PROFILE` marks the session, it is not a setting |
| retired words | runner, vendor (→ agent); router for the daemon (→ proxy); slot, tier (→ model alias; "tier bucket" stays: an alias's ordered Databricks list in `internal/assets/router/table.json`); leg (→ dispatch); family (→ provider); pin, preference, saved override (→ agent record; `models --pin` keeps its name); first-party (→ Anthropic, or the agent's own login) |

| Provider | Profiles | Auth | Secret |
| --- | --- | --- | --- |
| anthropic | `ultra` · `anthropic` | `cli` · `key` | `CLAUDE_CODE_OAUTH_TOKEN` (optional, headless Max) · `ANTHROPIC_KEY` |
| databricks | `dev`, `qa`, `prod` · service principals | `oauth` · `m2m` | `DATABRICKS_<PROFILE>_OAUTH` · `DATABRICKS_<PROFILE>_M2M` |
| github | `copilot` (own login), one row per GitHub username | `cli` (gh / `copilot login`) | `COPILOT_GITHUB_TOKEN` (optional; beats gh's active account) |
| openai | `chatgpt` · `openai` | `cli` · `key` | none · `OPENAI_KEY` |
| google | `antigravity` | `cli` | none |
| magnitude | `local` (127.0.0.1:10100, chat only) | `key` (`echo local`) | none |

opencode's go/zen accounts stay outside the tree for now (`OPENCODE_API_KEY`). A Claude subscription keeps Remote
Control; API keys pay per token. For headless Max, configure mints `claude setup-token` into vault
`CLAUDE_CODE_OAUTH_TOKEN`.

## Providers

```bash
claude-code doctor                               # binaries, providers, credentials and proxy
claude-code vault ls providers [name]            # provider rows and credential state
claude-code configure provider --all [<profile>] # sign-in checks; --check requires all to pass
claude-code switch <profile> [--dry-run]         # session profile; --profile selects one launch
claude-code models discover [--profile <p>]      # live preview; --apply saves; models -h: --pin, --live
claude-code models learn                         # router/fit.json; 14-day shadow, then auto reorders
```

| Topic | Rule |
| --- | --- |
| Rows | Built-ins: `internal/assets/providers/defaults.json` (provider-keyed). The vault's provider overlay (rows from `configure github\|databricks`) replaces a built-in **by name**; `null` removes it. A profile sets `protocol` (`anthropic\|openai\|responses\|gemini`), `base_url`, extra `routes`, `auth` (may set its own header), model aliases and upstream `headers`; the registry sets `default` and a `fallback` ladder (which uses the proxy). Claude alias pins steer each profile's slot; an unpinned Databricks slot uses Claude Code's id, mapped by the proxy |
| Vault | `state/vault.db` holds custom launch env, provider/agent overlays and `key_command` as one JSON document, plus sealed secrets. An env value may name `@secret` for the vault secret of that name. Agent records carry route objects (`provider`, `profile`), model, effort and alias pins. Verbs: `claude-code vault -h` |
| Discovery | Preview is the CLI default; `/discover-models` applies by default. `--apply` appends to sealed records scoped by profile, routes, spelling and account; keeps aliases, pins and the legacy menu; missing entries stay saved. Saved choices feed the configure and agent pickers and routed OpenCode catalogs; Codex takes Responses entries only. Copilot needs an explicit profile login and saves additions as history only (its picker uses the live catalog) |
| Proof | **A listing proves neither inference access, tool support nor current availability.** Verify a route with a real `claude-code agents ask`, never `curl` |
| Dropped ids | `models discover --drop <id>[,<id>] --apply` removes and blocks re-adding; `--undrop` reverses. Only an explicit 400 `This endpoint <id> is deprecated` or 403 `... available only via Unity Gateway` drops automatically (`--apply`/`--verify` probes, or the proxy on a real response). Pickers, auto and `opencode catalog sync` skip dropped ids; `catalog add` refuses them |
| Probe verdicts | `models discover --apply\|--verify`, `databricks check`, `opencode catalog sync --verify`: `ok`, `deprecated`, `fail`, `transient`, `missing`, `broken` (2xx stream with no content, no terminator or an error frame; never auto-dropped). `databricks check` sends one `max_tokens=1` message and never waits out a 429 |

## Credentials

| Topic | Rule |
| --- | --- |
| Source order | First non-empty source wins, name by name: the canonical name (`ANTHROPIC_KEY`) in process env, then the vault (AES-256-GCM); then `auth.env` (`ANTHROPIC_API_KEY`) the same way; then `auth.file`; then `auth.command` (prints the credential; cached `auth.ttl` seconds, default 300, re-run on 401), e.g. `"auth": {"type": "key", "command": "op read op://Private/example/credential", "ttl": 3600}`. Sealed `oauth`/`m2m`/`pat` credentials come from the vault only; `cli` profiles use the CLI's own login |
| Helper | `claude-code resolve --secret --profile <p>` is Claude Code's `apiKeyHelper`; no key lands in `settings.json`. `vault ls providers` and doctor name the source, never the value |
| Redaction | Credential verbs (`vault get`, `resolve`, `gateway proxy --client-token`, `tailscale --token`) redact unless `--secret`, which only the main session may use. Leaves receive credentials at launch through vault env `@secret` or overlay `set` with `@secret:<NAME>` |
| Databricks | `oauth` seals refresh and access tokens together; `pat` is sealed; `m2m` mints from its sealed SP secret. `databricks token [--copy]` shows type, length and expiry only; a copy clears after 30 s and avoids WSL Win+V history (a clipboard manager or a killed clear process can retain it) |
| Vault key | 32 random bytes from `HARNESS_VAULT_KEY` → OS keyring (service `claude-code`) → `key_command` (a JSON argv, no shell). No key file is written; a headless box sets the first or the last. `HARNESS_VAULT_KEY` is moved out of every `claude-code` process's env at start (`vault.AdoptEnvKey`): only the launched Claude Code session gets it. `vault rotate-secret` re-seals and keeps old keys |
| Transcripts | `doctor --secrets --fix` masks idle Claude and harness transcript stores in place at the same byte length; optional paths restrict the pass (Codex and Copilot stores not yet). `--secrets` scans transcripts modified within seven days (`--days N`, `0` = all); `--since N` limits git commits only |

```bash
claude-code vault set [secrets KEY]                  # bare on a terminal = guided dialog
claude-code vault import keys.env                    # then delete the plaintext file
claude-code vault get --secret KEY... | ssh box claude-code vault import - --yes
claude-code doctor --scan|--git|--secrets            # leak audits; never print values
```

### Environment overrides

Read from process env (set in the shell or the vault's `env`; not pins):

| Name | Effect |
| --- | --- |
| `HARNESS_KEEP_ENV` | names an agent CLI child keeps; codex, copilot, gemini, opencode otherwise drop every inherited `*_KEY`, `*_TOKEN`, `*_SECRET`, `*_PASSWORD`, `*_CREDENTIALS` but their own login (launch values added after) |
| `COWORKER_OVERLAY` | dispatch document (`agent.md` → Overlay) |
| `AGENT_ERROR_FALLBACK` | process env beats vault env; values: Routing precedence → Fallback |
| `HARNESS_KEYRING=off` | skip the OS keyring when finding the vault key |
| `HARNESS_HEADERS` | `Name: value` lines, ≤ 4 KiB, added upstream; invalid lines dropped; auth, attribution and framing headers cannot be overridden |
| `HARNESS_EGRESS_HOST` | set by `--remote <h>`; workspace requests leave through that ssh host |
| `HARNESS_REMOTE_BIN` | the remote `claude-code` binary for `--host` runs |
| `CLAUDE_REMOTE_HOST` | comma list; the first is what `--host auto`/`--remote auto` name (`network.md`) |
| `HARNESS_MODEL_CACHE_TTL` | Go duration a discovery snapshot stays fresh for launches and copilot (`24h`) |
| `HARNESS_USAGE_CACHE_TTL` · `HARNESS_USAGE_WARN_PCT` | usage fetch freshness, s (60; 0 = refetch) · quota warn %, `(0,100]` (80) |
| `HARNESS_ALLOW_OPENCODE_2X` | any value lets one install link an opencode newer than 1.x |
| `CLAUDE_RECALL_SEMANTIC=0` | memory recall ranks by keyword only |
| `OPENCODE_DB` | opencode's database: a name under its data dir, an absolute path, or `:memory:` |
| `DATABRICKS_CONFIG_FILE` | Databricks CLI config file (`~/.databrickscfg`) |
| `CLAUDE_WL_PASTE_PROXY` | `wl-paste` proxy: `0` off, `1` intercept, `reject`; unset = automatic |

## Routing precedence

Inspect the first hop and model: `claude-code gateway resolve <agent> [--model m] [--profile p] [--overlay '{...}']
[--all-profiles [--live]]`.

| Rule | Detail |
| --- | --- |
| One interface | Flags (`--profile`, `--model`, `--as`, `--fallback`, `--host`, `--remote`), `COWORKER_OVERLAY`, waves, coworker specs, `configure` menus and agent records normalise into one overlay whose route is one unit, taken whole from one source; launch, preflight, labels and `ran on` read it |
| Model string | Only a plain model id, an alias or `auto`; the profile/provider travels as the route (overlay `{"provider":"databricks","profile":"qa"}`, `--profile`, `--provider` or the record). A prefixed value such as `dev:opus` is refused at every input, naming that overlay form. `auto` rotates models only, never the route. Every Claude alias resolves on the session's own profile: a cross-profile alias pin is ignored with a note |
| Model order | `--model` > an external agent's shell `<AGENT>_MODEL` > the record's `model`. `switch` and `<agent> profile` write the record |
| Profile order | Route whole from the first source naming any of it: `--profile` or overlay `profile` (provider from that row, never the session) > overlay `provider`, then `account` > the session profile (with its model for the agent) > the record's profile or account > the registry default > the agent's own sign-in row. Overlay `{"provider":"databricks","profile":"auto"}` or a pool pin picks the pool before these (first valid workspace in vault order dev, prod, qa; least-busy under `auto`); a record on the agent's own sign-in row (copilot's GitHub, gemini's Google) skips the session |
| Typed model checks | Absent from a fresh listing = refused under any fallback, nearest ids named; no fresh listing = unverified; an unknown id on an own-login or custom row with no listing or snapshot is noted, not refused. A runtime-gone model is refused under any fallback; a GitHub login's model is checked against its Copilot catalog snapshot |
| Spelling | Databricks `databricks-<canonical>` (a bare id gains the prefix only when the workspace serves it); first-party Anthropic bare; GitHub, ChatGPT and agy dotted. Claude 5+ is 1M by default; `[1m]` only for opus/sonnet 4.x |
| Fallback | `AGENT_ERROR_FALLBACK`, `--fallback`, overlay `fallback`: `none` \| `pin` \| `agents` \| `all` (`1`/`true`/`yes` = `all`). Unset = `agents` for a bare top-level ask (`router.BareFallback`); a dispatched child or an overlay-confined ask keeps `none`. `pin` = requested route > agent record > record `fallback` > stop. Set with `configure agents <agent> profile=<p> model=<m> fallback=<p>` (empty clears) |
| Pool table | `claude-code gateway resolve all --model auto --all-profiles [--task <brief>]` peeks every rotation row × agent × tier without moving rotation history; claude has no rows (its `auto` runs the brief's tier model on its one profile) |
| Labels | `ran on` names what served, each fallback hop included; dispatch and session-start labels share the resolver |

## Model selection

Name the alias (`opus`/`sonnet`/`haiku`/`fable`), never a concrete id: `defaults.json` plus the vault overlay map
each alias per provider.

| Topic | Rule |
| --- | --- |
| Databricks alias | The first member of its bucket (`internal/assets/router/table.json` → `databricks`) the agent can run and, with a fresh listing, the workspace lists READY. Explicit `--model`, overlay `model` and record model outrank the bucket |
| GPT family | `sol`, `astra`, `terra`, `luna` = the highest version the row's listing serves READY (`6.1` = `6-1` < `6.2` < `7`); no listing or member falls back to today's id. A concrete id stays that id |
| Which alias | `opus` for architecture and max-reasoning research; `sonnet` for review, orchestration and exploration; planning inherits the session model (`agents/Plan.md`); `haiku` for frequent cheap leaves; `gemini` for sweeps beyond a session window (1M tokens) |

## Served-aware Databricks routing

`configure routing` → `servedAware` (off by default) checks codex, copilot and opencode picks against the cached
listing (`state/harness/preflight/served-<profile>.json`, 24h). Off, cold or stale reads as the static menu; routing
never touches the network. Auto pools and cold or empty listings: `agent.md` → Model precedence.

| Topic | Rule |
| --- | --- |
| Preflight | Refuses an unlisted name (cold listing: skipped with a note); needs a token covering the run timeout plus 2 minutes, unless keepalive or an SP mint just renewed it. Never blocks a launch over 30 seconds |
| Refresh | `make install`, `doctor --refresh`, `models preflight --live`; when on, also `switch`, `<agent> profile`, `configure` exit and a detached session-start refresh (which also runs the daily learn steps) |
| A swap ignores the alias | A non-READY alias-derived pick becomes the first READY entry in menu order, so sonnet can land on opus; menu order is the control. A typed or record model that is not READY is never swapped: it is skipped (`<m> is not served on <p>`) |
| Live rescue | A codex `ENDPOINT_NOT_FOUND` marks the model unserved for 1h and retries once on the next READY Responses model; an exact `--model` never retries |
| Capability, quota | A fresh listing's `api_types` decide whether codex can use a model (Grok stays out). An OpenCode own-plan usage limit fails fast as `quota`, holding `opencode·go` until its reported reset |

## Databricks routes (key rule)

| Agent | Route |
| --- | --- |
| all | Workspace serving endpoints, never a gateway product (`options.wire` other than `serving` is refused): claude `<workspace>/serving-endpoints/anthropic`, codex `/responses`; copilot and opencode pick per model (Claude `/anthropic`, Responses-only GPTs `/responses`, else `/chat/completions`) |
| gemini on Databricks | agy speaks chat/completions through the proxy's `openai` passthrough: any served chat model typed with `--model` (or `auto`) runs; no model or a tier alias runs its Gemini pin. Responses-only models (`gpt-6-1-sol`, `gpt-6-astra`, `gpt-6-sol`, `gpt-5-5`, `gpt-5-5-pro`) are refused for it: use codex, copilot or opencode |
| gemini, no `--profile` | A typed `databricks-*` model goes to the session's Databricks row, a Gemini model to the Google sign-in row (unless a `GEMINI_PROFILE` pin holds); an unprefixed `claude-*` or `gpt-oss-120b` follows the profile in force. The profile in force picks the backend, never the model name |
| gemini on Google | Models are catalog id plus effort (`gemini-4-hydrogen-xhigh`, `claude-sonnet-5-5-medium`, `gpt-oss-120b`); efforts live in `internal/assets/models/catalog.json` `efforts`, an unlisted one fails before agy launches. `--autonomous` is dropped (agy's `--mode auto` is account-gated). agy signs in by running `agy` (there is no `agy auth login`). `gateway resolve`, `agents label` and `usage` read `agy -p /usage` (cached 10 min, no quota spent): under 15% left warns; a model at 0% is held until its reset |

## Databricks service-principal identity

| Topic | Rule |
| --- | --- |
| Pairing | A u2m (`oauth`) row may pair an SP: `auth.spClientId` plus sealed `DATABRICKS_<PROFILE>_M2M`. `identity` is `auto` (default) \| `user` \| `sp` (`claude-code databricks identity --profile <p> auto\|user\|sp`). Precedence: `--as` > the row's `identity` > `auto` |
| auto, user, sp | `auto` serves the paired SP first when no user login is stored or a dead login is recorded; otherwise the user token, then `oauth.MintM2M` on rejection, login-required or an unreadable vault, with a one-line stderr note. `user` never mints the SP; `sp` mints only the SP. The SP never refreshes the user login |
| Headless | `agents ask`, `--batch`, `--background`, `--live`, `--host` with no `--as` run a paired `auto` row as its SP first, falling back to the user login with a note when the secret is missing or the mint rejected |
| Browser | None opens except `databricks login` on a row with no stored SP secret (or `--as user`, or `--remote`) at an interactive prompt; on an `sp` row, or `auto` with a stored SP secret, `login` mints the SP. `--remote <host> databricks login` always signs the user in and seals the token here; `--host` forwards the callback port. A browser login without `--remote`, `--no-browser` or `--paste` takes the first `CLAUDE_REMOTE_HOST` entry as `<host>` (not on that host itself). Flags: `claude-code databricks login -h` |
| Dead login | `needs_login` is stored with its times in `state/harness/cache/login-state/<profile>.json`; doctor, `databricks check --all`, the status line and proxy errors report it. No timer re-probes it; sealing a login (including `vault set`/`import` with `refresh`) clears it |
| Refresh | The proxy refreshes before expiry in the background; callers wait only in the last minute. A u2m refresh token is single-use, so a sent exchange always runs to its vault write: proxy stop, CLI exit and the launcher wait for it (up to 2m15s). A failed write reports `seal_failed`; a process killed between send and save loses that login (renew: `claude-code databricks login --profile <p>`) |
| Throttling | SP mints and endpoint listings retry 3 times with back-off, honouring `Retry-After`. A u2m refresh or login code is never resent after any HTTP reply. Model traffic uses the proxy's cool-down (30 s default, 5 min max). A 401/403 refresh adopts a token a peer just minted instead of minting again |

## Proxy

```bash
claude-code gateway proxy [--start|--stop|--restart|--status]   # bare = --status
claude-code gateway proxy --serve --scope <team>@<id> # standing scoped proxy on a free port, until signalled
```

| Topic | Rule |
| --- | --- |
| Direct or proxy | `claude` launches **direct** when the provider speaks `anthropic`, every alias stays on it and no `fallback` is set; otherwise through the loopback proxy (`127.0.0.1:18765`, on demand). The proxy disables Remote Control, so a subscription session stays direct under a `fallback` ladder |
| Request path | (1) requires a loopback `Host` and a scoped token (Session tokens below); (2) resolves a plain model id or alias on its route and strips `[1m]`; (3) passes `anthropic` routes through, translates Messages ⇄ chat-completions for `openai` routes (streaming, tools); (4) refreshes the credential and replays once on 401/403 (the error names the remedy for the row's auth type); (5) fails over along `fallback` on 429/5xx/connect error before the first byte; (6) on a hard-quota 429 demotes opus → sonnet → haiku and skips the dead model for 30 minutes; (7) returns an upstream 400 `prompt is too long` as a clean `invalid_request_error`, never retried |
| Upstream | Provider hostnames resolving into the local network are refused (a literal IP or `localhost` is allowed). Upstream requests carry `User-Agent: claude-code/<version> <agent>` |
| Daemon binary | The shared daemon and standing scopes spawn from installed `bin/claude-code`, never a lane or `/tmp` build. `make install` runs `gateway proxy --restart --if-changed`; the status line and doctor compare `proxy.json`'s executable SHA-256 with the installed binary, and the first idle poll replaces a stale or down daemon. Streams drain up to 2 minutes while the replacement (with new token code) serves; `--stop` waits as long |
| Jev | `claude-code gateway jev` (flags: `-h`) runs the Open-Jev classifier; `--serve` restores the old login item if the server stays down. `train-jev.sh` is a thin front for it; `doctor` has a `jev` row |

### Session tokens

| Topic | Rule |
| --- | --- |
| Lifetime | Signed, not stored, under a key derived from the router secret and the config dir, so every daemon of the config accepts them. Cannot be revoked: a token ends when its process exits, at expiry (one year) or when `CLAUDE_CODE_ROUTER_SECRET` rotates, which refuses every live token once (a passthrough session then needs a relaunch) |
| Refusal | Every 401 the proxy itself gives carries `X-Claude-Code-Proxy-Refusal: session-refused`; `resolve --proxy` and a headless run re-mint once, and neither marks the provider |
| Fence | A token carries the launch's confinement fence (the profiles the overlay confines it to); a scoped proxy never widens it |
| Legacy | Tokens from the previous stored-token build keep their old rules while `sessions.json` lists them; that file is read, never written |

## Proxy teams and scopes

Schema: `internal/proxy/proxyteam`; shipped rows: `internal/assets/proxy/teams.json`; vault overlay `proxy-teams`
replaces or adds rows by name. The default `shared` team takes unclaimed kinds; `phase` takes `group`, runs in its
owning wave/batch and falls back to `shared`. Standing proxies: `network.md`.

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
claude-code opencode catalog sync --profile dev [--dry-run|--apply] [--refresh] [--verify]
claude-code opencode catalog check --profile dev --all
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
| `databricks api` | `claude-code databricks api <path> --profile <p> [--as user\|sp]` is an authenticated GET, so no one reaches for `curl` with a token. Databricks profiles only; the path must be plain (no scheme, host, escapes, `..` or `//`; a query holds only letters, digits and `_=&.,-`); no redirect is followed, body capped at 8 MiB, the token is never printed; 429/502/503/504 retry up to 3 times. Allowed prefixes and segment counts: `internal/dev/databricks/api.go` (a refusal names them). The serving-endpoints listing includes each creator's address: do not paste its output off the machine |
| Cost keys | Per Databricks profile (others are refused), USD per million tokens; `warehouse_id` is 1–64 letters/digits, empty clears it; `options.prices={}` clears the table; rates must be finite and nonnegative. `claude-code usage --cost --days 7` estimates local ledger tokens × profile prices, counting 1-hour cache writes as writes; it is not an invoice. There is no system-table billing report: never request grants; use paired SPs for Databricks needs |
| Ledger | Each metered row of `state/usage/ledger.jsonl` carries `first_ms`, `total_ms` and `cost_usd` for the attempt that served; `cost_usd` uses the profile's `options.prices`, else the Databricks list price, else 0 |
| Route weights | The pick scores price, headroom and latency (default 0.4, 0.4, 0.2; `configure routing weights.price=<0-1>` and `weights.latency=<0-1>`, headroom is the remainder). Latency comes from the ledger's first-byte times over 7 days; with none it drops out and the other two are rescaled |
| Spend cap | `configure routing spendCap.sessionUSD=<usd>` and `spendCap.dayUSD=<usd>` cap metered USD per session and per local day (off until set; empty clears). At a cap the proxy drops metered rows and tries unmetered `cli` subscription rows; with none left it refuses 402 `billing_error` with `X-Claude-Code-Proxy-Refusal: spend-cap`. Subscription rows and `count_tokens` are unaffected; a request with no session id is held only by the day cap. A ledger read error fails open. Costs land after calls, so in-flight requests can overshoot. Doctor reports caps and today's spend |
| Gemini built-in tools | `configure provider <p> options.google_tools=url,code` records the built-ins a Databricks row serves, from a probe (`search\|url\|code`; empty clears). Unset = unprobed: preflight prints one warning (`gemini: google tools unprobed on <row>; sent as asked`), then the proxy sends what the caller asked and the upstream answers. Chat routes strip and ignore the Google tools header. Search is refused when cross-region processing is disabled; web search stays Tavily (`internal/proxy/server/websearch.go`) |
