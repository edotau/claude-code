---
paths:
  - "internal/routing/databricks/**"
  - "internal/platform/vault/**"
  - "internal/proxy/**"
  - "internal/dev/databricks/**"
---
# Credentials, Proxy, Databricks

Credentials, environment overrides, the proxy and Databricks specifics. Task-first Databricks how-to:
`skills/dbx-expert/SKILL.md`. Secrets: CLAUDE.md hard rule 2. Provider schema, routing and model selection:
`providers.md`.

## Credentials

| Topic | Rule |
| --- | --- |
| Source order | First non-empty source wins, name by name: the canonical name (`ANTHROPIC_KEY`) in process env, then the vault (AES-256-GCM); then `auth.env` (`ANTHROPIC_API_KEY`) the same way; then `auth.file`; then `auth.command` (prints the credential; cached `auth.ttl` seconds, default 300, re-run on 401), e.g. `"auth": {"type": "key", "command": "op read op://Private/example/credential", "ttl": 3600}`. Sealed `oauth`/`m2m`/`pat` credentials come from the vault only; `cli` profiles use the CLI's own login |
| Helper | `claude-code resolve --secret --profile <p>` is Claude Code's `apiKeyHelper`; no key lands in `settings.json`. `vault ls providers` and doctor name the source, never the value |
| Redaction | Credential verbs (`vault get`, `resolve`, `gateway proxy --client-token`, `tailscale --token`) redact unless `--secret` (main session only, R14). Leaves receive credentials at launch through vault env `@secret` or overlay `set` with `@secret:<NAME>` |
| Databricks | `oauth` seals refresh and access tokens together; `pat` is sealed; `m2m` mints from its sealed SP secret. `databricks token [--copy]` shows type, length and expiry only; a copy clears after 30 s and avoids WSL Win+V history (a clipboard manager or a killed clear process can retain it) |
| Vault key | 32 random bytes from `HARNESS_VAULT_KEY` → OS keyring (service `claude-code`) → `key_command` (a JSON argv, no shell). No key file is written; a headless box sets the first or the last. `HARNESS_VAULT_KEY` is moved out of every `claude-code` process's env at start (`vault.AdoptEnvKey`): only the launched Claude Code session gets it. `vault rotate-secret` re-seals and keeps old keys |
| Transcripts | `doctor secrets --fix` masks idle Claude and harness transcript stores in place at the same byte length; optional paths restrict the pass (Codex and Copilot stores not yet). `doctor secrets` scans transcripts modified within seven days (`--days N`, `0` = all); `--since N` limits git commits only |

```bash
claude-code vault set [secrets KEY]                  # bare on a terminal = guided dialog
claude-code vault import keys.env                    # then delete the plaintext file
claude-code vault get --secret KEY... | ssh box claude-code vault import - --yes
claude-code doctor scan|git|secrets            # leak audits; never print values
```

- **No Anthropic account for external agents** (owner, 2026-11-30): codex, copilot, gemini, opencode and pi never
  use the `anthropic` rows, `ANTHROPIC_API_KEY`/`ANTHROPIC_KEY` or a claude.ai login. Overlay and pins refuse them,
  ladders skip the rows, child env drops the keys even under `HARNESS_KEEP_ENV`, the advisor refuses them
  (`agent.Serves`, `ask.canUse`, `proc.ScrubAgentCredentials`).

### Environment overrides

Read from process env (set in the shell or the vault's `env`; not pins):

| Name | Effect |
| --- | --- |
| `HARNESS_KEEP_ENV` | names an agent CLI child keeps; codex, copilot, gemini, opencode otherwise drop every inherited `*_KEY`, `*_TOKEN`, `*_SECRET`, `*_PASSWORD`, `*_CREDENTIALS` but their own login (launch values added after) |
| `COWORKER_OVERLAY` | dispatch document (`agent.md` → Overlay) |
| `AGENT_ERROR_FALLBACK` | process env beats vault env; values: `providers.md` → Routing precedence → Fallback |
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
| `JEV_SERVE=latest` | a finished Jev training job serves its newest kept pass; unset = serve by hand |

## Databricks routes (key rule)

| Agent | Route |
| --- | --- |
| all | Workspace serving endpoints (`options.wire` other than `serving` is refused); never Unity AI Gateway (`providers.md` → Gateway-only row): claude `<workspace>/serving-endpoints/anthropic`, codex `/responses`; copilot and opencode pick per model (Claude `/anthropic`, Responses-only GPTs `/responses`, else `/chat/completions`) |
| gemini on Databricks | agy speaks chat/completions through the proxy's `openai` passthrough: any served chat model typed with `--model` (or `auto`) runs; no model or a tier alias runs its Gemini pin. Responses-only models (catalog `responses_only`) are refused for it: use codex, copilot or opencode |
| gemini, no `--profile` | A typed `databricks-*` model goes to the session's Databricks row, a Gemini model to the Google sign-in row (unless a `GEMINI_PROFILE` pin holds); an unprefixed `claude-*` or `gpt-oss-120b` follows the profile in force. The profile in force picks the backend, never the model name |
| gemini on Google | Models are catalog id plus effort (`gemini-4-hydrogen-xhigh`, `claude-sonnet-5-5-medium`, `gpt-oss-120b`); efforts live in `internal/assets/models/catalog.json` `efforts`, an unlisted one fails before agy launches. `--autonomous` is dropped (agy's `--mode auto` is account-gated). agy signs in by running `agy` (there is no `agy auth login`). `gateway resolve`, `agents label` and `usage` read `agy -p /usage` (cached 10 min, no quota spent): under 15% left warns; a model at 0% is held until its reset |

## Databricks service-principal identity

| Topic | Rule |
| --- | --- |
| Pairing | A u2m (`oauth`) row may pair an SP: `auth.spClientId` plus sealed `DATABRICKS_<PROFILE>_M2M`. `identity` is `auto` (default) \| `user` \| `sp` (`claude-code databricks identity --profile <p> auto\|user\|sp`). Precedence: `--user` > the dispatch overlay's `identity` > the row's `identity` > `auto`; `sp` is reachable only through those two settings, never a flag |
| auto, user, sp | `auto` serves the paired SP first when no user login is stored or a dead login is recorded; otherwise the user token, then `oauth.MintM2M` on rejection, login-required or an unreadable vault, with a one-line stderr note. `user` never mints the SP; `sp` mints only the SP. The SP never refreshes the user login |
| Headless | `agents ask`, `--batch`, `--background`, `--live`, `--host` with no `--user` run a paired `auto` row as its SP first, falling back to the user login with a note when the secret is missing or the mint rejected |
| Browser | None opens except `databricks login` on a row with no stored SP secret (or `--user`, or `--remote`) at an interactive prompt; on an `sp` row, or `auto` with a stored SP secret, `login` mints the SP. `--remote <host> databricks login` always signs the user in and seals the token here; `--host` forwards the callback port. A browser login run over ssh (`SSH_CONNECTION` or `SSH_TTY` set) without `--remote`, `--no-browser` or `--paste` takes the first `CLAUDE_REMOTE_HOST` entry as `<host>` (not on that host itself); a local session opens the browser on this machine. Flags: `claude-code databricks login -h` |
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
| Advisor bridge | On a Databricks Anthropic route the advisor server tool (`advisor_20260301`, e.g. `advisorModel: fable`) becomes a client tool, and the proxy adds the tool when the launcher marked the session (`X-Claude-Code-Advisor`) and Claude Code did not send it; the launcher sets `advisorModel` and the mark only on a proxied `--model fable` launch when a source is available, and launch removes a Fable `advisorModel` line from settings.json when no source is configured (backup kept; a hold never removes it; owner 2026-11-29): on a call the proxy asks the tool's model (default `claude-fable-5-2`) on the `anthropic` provider and returns the advice as the tool result (`internal/proxy/server/advisor.go`). The consultation sees a JSON-lines transcript plus the last 5 images or documents (no thinking, tools or betas), and runs only when that row is first-party and the token has no fence that omits it. The consultation uses the sealed subscription token first (unmetered: no spend cap, no ledger cost), then the `anthropic` API key when none is sealed or the subscription answers 401, 403 or 429; a source that answers 429 is held until Retry-After (else 30 s, at most 5 min; also in quota.json as `advisor:<source>`); with no source available the tool is not added; the `call=advisor` proxy.log line names `source=subscription\|apikey`. `max_uses` (default 3) counts every billed consultation; the API-key path checks the spend cap first and writes a ledger row; a failed consultation returns an error result and the turn goes on |
| Jev | `claude-code gateway jev` (flags: `-h`) runs the Open-Jev classifier; `--serve <checkpoint>\|latest` restores the old login item if the server stays down. A passing run is kept as `round<N>-pass-checkpoint-<tasks>` with a report recording its input contract; `latest` is the highest round on the contract the harness sends, and `--status` names it. `train-jev.sh` is a thin front for it; `doctor` has a `jev` row. `--iterate [MODEL [TEACHERS]]` (default `jev argon,astra`; MODEL is a checkpoint dir or a Hugging Face/Magnitude id resolved to a checkpoint built on it) runs the trainer dir's `iterate.sh` detached: harvest, fresh gold, judge votes and synth, train, `--rounds` times; log `<out>/job/iterate.log` |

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
| `databricks api` | `claude-code databricks api <path> --profile <p> [--user]` is an authenticated GET, so no one reaches for `curl` with a token. Databricks profiles only; the path must be plain (no scheme, host, escapes, `..` or `//`; a query holds only letters, digits and `_=&.,-`); no redirect is followed, body capped at 8 MiB, the token is never printed; 429/502/503/504 retry up to 3 times. Allowed prefixes and segment counts: `internal/dev/databricks/api.go` (a refusal names them). The serving-endpoints listing includes each creator's address: do not paste its output off the machine |
| Cost keys | Per Databricks profile (others are refused), USD per million tokens; `warehouse_id` is 1–64 letters/digits, empty clears it; `options.prices={}` clears the table; rates must be finite and nonnegative. `claude-code usage --cost --days 7` estimates local ledger tokens × profile prices, counting 1-hour cache writes as writes; it is not an invoice. There is no system-table billing report: never request grants; use paired SPs for Databricks needs |
| Ledger | Each metered row of `state/usage/ledger.jsonl` carries `first_ms`, `total_ms` and `cost_usd` for the attempt that served; `cost_usd` uses the profile's `options.prices`, else the Databricks list price, else 0 |
| Route weights | The pick scores price, headroom and latency (default 0.4, 0.4, 0.2; `configure routing weights.price=<0-1>` and `weights.latency=<0-1>`, headroom is the remainder). Latency comes from the ledger's first-byte times over 7 days; with none it drops out and the other two are rescaled |
| Spend cap | `configure routing spendCap.sessionUSD=<usd>` and `spendCap.dayUSD=<usd>` cap metered USD per session and per local day (off until set; empty clears). At a cap the proxy drops metered rows and tries unmetered `cli` subscription rows; with none left it refuses 402 `billing_error` with `X-Claude-Code-Proxy-Refusal: spend-cap`. Subscription rows and `count_tokens` are unaffected; a request with no session id is held only by the day cap. A ledger read error fails open. Costs land after calls, so in-flight requests can overshoot. Doctor reports caps and today's spend |
| Gemini built-in tools | `configure provider <p> options.google_tools=url,code` records the built-ins a Databricks row serves, from a probe (`search\|url\|code`; empty clears). Unset = unprobed: preflight prints one warning (`gemini: google tools unprobed on <row>; sent as asked`), then the proxy sends what the caller asked and the upstream answers. Chat routes strip and ignore the Google tools header. Search is refused when cross-region processing is disabled; web search stays Tavily (`internal/proxy/server/websearch.go`) |
