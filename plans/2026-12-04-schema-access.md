# Plan: Access schema (reachability, credentials, capability, vendor config, child env)

Suggested slug: schema-access

Date: 2026-12-04. Snapshot: `c2aa14027` (line numbers drift; type and function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Intended home: `~/.claude/plans/claude-code/2026-12-04-schema-access.md`. Written here because plan mode permits
edits to this one file only; move it without changes.

## Context

**Goal.** Design only, no code: the ACCESS part of the schema catalog asked for in
`2026-12-04-inventory-as-found.md`. Every type
and enum value is defined once and can be followed through one DAG: credential → login state → served models →
inventory → resolved route → capabilities → vendor config files + child env.

**Vocabulary** (`~/.claude/rules/providers.md`): agent = CLI, provider = endpoint platform, profile = account,
model = plain id; pi is a runner. `I/` = `/Users/edotau/.claude/internal/`.

**Checked against the code (the design rests on these).**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| Auth types are one closed set on disk | Holds | `I/routing/providers/authtype.go:957-976` (`authTable`: oauth, m2m, pat, key, cli, none) |
| "Is this login dead" has four stores | Holds | `loginRecord` 10 min retry window (`providers/loginstate.go:59-71`); `Entry.AuthReason/AuthAt` 6 h (`router/state.go:66-67,321`); `Entry.Verified` 15 min / 30 s (`router/state.go:79-97`); vault `verify_status` 6 h (`platform/vault/vault.go:360-361`, `dev/configure/keys.go:241`) |
| Six vocabularies describe one fact | Holds | `AuthVerdict` (`authtype.go:1011-1016`); probe (`authorize.go:237-243`); router `Verdict.Status` ok/auth/unknown (`agent/preflight.go:381-396`); `CredSource` (`authstate.go:159-166`); `UnacceptedKind` (`agent/accept.go:24-29`); `ModelRoute.Served` (`agent/modelroute.go:60-63`) |
| A Claude child holds the vault master key | Holds | `injectVaultKey` puts `HARNESS_VAULT_KEY` in the plan (`driver/claude/launch.go:237-245`); `EnvClaude` keeps it (`agent/env.go:31`, `platform/proc/envscrub.go:93`) |
| `resolve --secret --profile <any>` has no scope check | Holds | non-proxy branch of `resolveToken` selects any registry profile and returns `providers.Credential` (`I/cli/providers.go:229-237`); the proxy branch does check (`launchScopeCovers`, `:217`) |
| A direct launch puts the real credential in child env | Holds for codex, opencode; not for claude | `codex.go:275` sets `HARNESS_CODEX_API_KEY` to `cred` whatever `ep.Routed` is (`agent/launch.go:155-163`); opencode `opencode.go:79`; claude direct uses the `apiKeyHelper` command instead (`driver/claude/launch.go:721`) |
| gemini and pi can run direct on a profile | **Wrong** | gemini refuses (`driver/gemini/gemini.go:253-255`); pi refuses `endpoint: direct` (`~/.claude/rules/agent.md` → Success & wires) |
| `oauth` is spelled `databricks-cli` by us | **Wrong** (vendor value) | `dev/databricks/ini.go:255` is the `~/.databrickscfg` `auth_type`; `databricks/oauth/oauth.go:34` is the OAuth client id. Ours are `oauth` (type), `u2m` (`tokenexpiry.go:128-133`), `user` (`identity.go:13-16`) |
| `Provider.Login` and `Auth.Login` mean different things | Holds | GitHub user (`providers.go:49-50`) vs. the CLI agent whose own sign-in serves the row (`providers.go:110`, `signin.go:54-57`, defaults `auth.login: codex`) |
| Ready-state checks disagree | Holds | `ServedModel.IsReady` treats `""` as ready (`served/cache.go:53`); `ModelInfo.ReadyChat` needs `READY` (`authorize.go:285`) |
| A TOML decoder and a YAML library are available | Half | `go.yaml.in/yaml/v4` direct, `BurntSushi/toml` indirect (`go.mod:15,23`) |
| Names `capability`, `vendorcfg`, `Inventory`, `Reach` are free | Holds | no `package capability|vendorcfg|access|reach`, no `type Inventory|Reach*|Capability` under `I/` |
| Budget reserve-then-release already exists | **Wrong** | `I/proxy/reserve.go` reserves proxy **team slots** (`EnsureTeam`), not money or tokens (confirmed by `2026-12-04-schema-usage-budgets.md`) |

**Approaches.**

- DECISION: one `Reach` status, one lifetime rule, one key per record; the four stores fold into one
  `LoginState` file per login that also holds that login's route rows. Rejected: keep `quota.json` as the home
  (it mixes quota, rotation and health under one lock; health then inherits quota's 15-minute staleness rule).
  Rejected: sqlite (≤ ~10 logins, read whole on every pick; no query a file scan does not answer).
- DECISION: extend existing types and keep every on-disk enum value that is already persisted (`oauth`, `m2m`,
  `pat`, `key`, `cli`, `none`, `user`, `sp`, `needs_login`, `rejected`); new names only where two meanings share
  one word. Rejected: a new parallel `access` registry beside `providers.Registry`.
- DECISION: capability and vendor config follow the parent plan's Interface 3 and 4 with the changes listed under
  "Differences from the earlier proposal" below. No third launch/dispatch overlay (R36): `Stage.Uses` is a
  pipeline key, the capability table is a registry row in the vault like `providers`.
- DECISION: nothing in this catalog refuses anything that runs today. Each leak closure is an owner decision in
  section 7 (R40).

**Researched ideas, weighed.**

| Idea | Verdict | Why |
| --- | --- | --- |
| Small Provider interface + optional interfaces + `As[T]` (ferro-labs) | Optional interfaces yes, `As[T]` no | Providers here are data rows, not code. Drivers already use optional interfaces by type assertion (`RecordModelSwapper`, `ModelWordResolver`, `LaunchStarter`: `agent/modelroute.go:98-146`, `engine.go:96`). No decorator wraps a driver, so `As[T]` has no caller. `Codec` uses the same optional pattern (T52) |
| Classified provider errors: reason, status code, retry-after (agent-sdk-go) | Adopt as `ReachError` (T32) | Replaces `AuthVerdict`, probe statuses and the text matches (`authorize.go:262`, `IsInvalidTokenResponse`) with one typed value that maps 1:1 to `Reach` |
| Circuit breaker honouring Retry-After with a non-tripping class | Adopt as state, no new breaker | It is `Reach` `held` (+ `held_until`) and the non-condemning `unreachable`; the holds already exist (`Entry.Cooling`, `ModelDead`, `ExhaustedUntil`). A new breaker would be a new gate (R40) |
| Stateless session-to-key pinning by rendezvous hashing (GoModel) | Not in this area | Would replace LRU rotation state for `profile: auto`; it picks among `Inventory` rows, so the routing area can adopt it later without a schema change |
| Budget reserve-then-release (otellix) | Owned by usage catalog | `I/proxy/reserve.go` reserves proxy team slots, not money; money/token holds are specified in `2026-12-04-schema-usage-budgets.md` §1.8 |
| MCP tools as a table of specs with ReadOnly/Destructive/Idempotent | Adopt as `ToolSpec` (T43) | Maps to MCP tool annotations; gives `Access` per tool instead of per server |
| Official `modelcontextprotocol/go-sdk` | Not needed for this schema | The schema only writes config that points at servers; adopting the SDK for a built-in server is a separate dependency decision (D10) |

## 1. Type catalog

Conventions: every id is a named `string` type with `Parse<Type>(string) (<Type>, error)` and `String()`;
timestamps are `time.Time` encoded RFC3339 UTC (`"2026-12-04T07:49:39Z"`); every persisted document's first key is
`schema` (int). "Req" = required, "Opt" = optional (`omitempty`/`omitzero`).

### 1.1 Identifiers

| # | Type (home package) | Purpose | Format | Example | Replaces |
| --- | --- | --- | --- | --- | --- |
| T1 | `AgentID` (`I/routing/agentid`) | A CLI that runs a model | enum: `claude`, `codex`, `copilot`, `gemini`, `opencode` | `codex` | bare `string` agent names; `Auth.Login` values |
| T2 | `RunnerID` (`agentid`) | The process that drives the agent's ask | enum: `cli` (the agent's own CLI), `pi` (the Pi runner wrapping a proxied ask) | `pi` | overlay `runner` values `cli`, `pi` (`auto` is a request, never a resolved value) |
| T3 | `ProviderID` (`I/routing/route`) | Endpoint platform | enum from the registry: `anthropic`, `databricks`, `github`, `google`, `magnitude`, `openai` | `databricks` | `route.Providers` (`route/route.go:16`), `Provider.Provider` |
| T4 | `ProfileID` (`route`) | One account on a provider; unique across providers | no `:` or whitespace (`route.CheckProfile`); state files need `^[A-Za-z0-9._-]+$` and not `.`/`..` (`providers/tokenexpiry.go:20-28`) | `ws1` | `Provider.Name`, `Route.Profile` |
| T5 | `LoginID` (`route`) | A (provider, profile) pair: the unit a credential signs in to | `<ProviderID>·<ProfileID>` (U+00B7) | `databricks·ws1` | `Provider.Account()` (`providers.go:288`), `router.AccountOf` (`router/state.go:359`), quota.json keys, login-state file stem, token-expiry stem and `.sp` suffix |
| T6 | `ModelID` (`I/routing/models`) | Plain model id as sent on the wire | non-empty, no profile prefix (`dev:opus` refused today, `UnacceptedPrefixed`), no `[1m]` marker | `databricks-gpt-5-2` | `Target.Model`, `ModelRoute.Model` |
| T7 | `RouteID` (`route`) | One (agent, provider, profile, model) | `<AgentID>@<LoginID>/<ModelID>`; the model is everything after the first `/` | `codex@databricks·ws1/databricks-gpt-5-2` | `router.VerdictKey` `profile\|account\|model\|effort` (`router/state.go:92`); label `<agent> → <provider>·<profile>/<model>` |
| T8 | `SecretName` (`providers`) | Vault name of a sealed value | `<PROVIDER>[_<PROFILE>]_<AUTH>`, segments upper-cased, non-alphanumerics → `_`, profile dropped when equal to provider (`authtype.go:52-64`); plus the fixed names in T19 | `DATABRICKS_WS1_M2M` | unchanged (`SecretName`, `AuthSecretName`, `keySecretName`) |
| T9 | `EnvName` (`I/platform/proc`) | Name of an environment variable; never a value | `^[A-Za-z_][A-Za-z0-9_]*$` | `HARNESS_CODEX_API_KEY` | bare strings in `ScrubDeny`, `OwnLoginEnv`, `LaunchEnv` |
| T10 | `CapabilityID` (`I/platform/capability`) | One thing an agent may use | `<Kind>:<name>`, name `^[a-z0-9][a-z0-9_-]{0,63}$` | `mcp:web_search` | none (new) |
| T11 | `TokenID` (`I/proxy`) | One minted session token | 16 lower-case hex (the `n` claim) | `9f2c41d07ab3e655` | `SessionClaims.Nonce` |
| T12 | `CredFP` (`providers`) | Opaque fingerprint of one credential generation; changes when the secret is re-sealed. Today it is a hash of vault set-times, never of secret bytes, and empty for an `auth.command` credential (`agent.CredentialFingerprint`, `agent/preflight.go:261-275`) | lower-case hex, or empty when no generation is known | `3b1f…` (16 hex) | `Verdict.CredFP` (`router/state.go:88`), `verdictFP` (`agent/preflight.go:253`), `loginRecord.Set` (vault set-time used as a generation mark) |

### 1.2 Registry and auth

**T13 `Registry`** (`providers.Registry`, unchanged shape) — the merged provider table. Fields: `default ProfileID`
(Req), `fallback []ProfileID` (Opt), `providers map[ProviderID]map[ProfileID]Profile` (Req; nested on disk as
today in `I/assets/providers/defaults.json`), `agentPlans`, `agentPlanFormat`, `opencodePlugins`, `routing` (routing
area; not redefined here). Replaces: itself.

**T14 `Profile`** — one registry row. Go type today `providers.Provider`; the type keeps its name until the routing
area renames it, the fields below are the access-relevant ones.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `provider` | `ProviderID` | Req | parent |
| (key) | `ProfileID` | Req | row name |
| `protocol` | `Wire` (T18) | Req | dialect `base_url` speaks |
| `base_url`, `routes` | `string`, `map[Wire]string` | one Req | endpoints per dialect |
| `auth` | `Auth` (T15) | Req | where the credential comes from |
| `account` | `string` | Opt | account name on the provider (a GitHub user). **Renames JSON `login`** (D5); matches overlay key `account` (`route.Route.Account`) |
| `headers`, `env`, `models`, `options`, `preset`, `host`, `cliProfile`, `concurrency`, `tokenCommand`, `opencodeID`, `opencode_fallback`, `modelPrefix` | as today | Opt | unchanged (`providers.go:45-76`) |

**T15 `Auth`** — credential source of one profile.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `type` | `AuthType` (T16) | Req | how the credential is obtained |
| `header` | `HeaderStyle` (T17) | Opt | default by protocol (`resolveKeyHeader`) |
| `env` | `EnvName` | Opt | vendor env/vault name a `key` may be read from (`ANTHROPIC_API_KEY`) |
| `file` | `string` path | Opt | file holding a `key` |
| `command` | `string` | Opt | command printing a `key`; cached `ttl` seconds (default 300) |
| `refreshCommand` | `string` | Opt | forces a fresh `command` credential |
| `ttl` | `int` seconds | Opt | cache life of `command` |
| `agent` | `AgentID` | Opt, only with `type: cli` | the agent whose own stored sign-in serves this row. **Renames JSON `login`** (D5) |
| `clientId`, `spClientId`, `accountId`, `workspaceId` | `string` | Opt | non-secret Databricks ids |

**T16 `AuthType`** (enum, on disk; unchanged values):

| Value | Meaning | Sealed in vault | Sends a token |
| --- | --- | --- | --- |
| `oauth` | user PKCE login; one sealed value holds refresh + cached access token; may pair a service principal | yes | yes |
| `m2m` | service-principal client-credentials mint from a sealed client secret | yes | yes |
| `pat` | sealed personal access token | yes | yes |
| `key` | static API key from env → vault → file → command | no (vault optional) | yes |
| `cli` | no harness-held credential; the agent's own stored sign-in is used (`auth.agent`) | no | no |
| `none` | endpoint needs no credential | no | no |

Replaces spellings: `u2m` (expiry `method`, `tokenexpiry.go:128`) = `oauth` + identity `user`; `databricks-cli`
stays a vendor value at the `~/.databrickscfg` boundary only.

**T17 `HeaderStyle`** (enum): `x-api-key` (Anthropic-style key header), `bearer` (`Authorization: Bearer`).

**T18 `Wire`** (enum, `I/routing/served`): `anthropic` (Messages), `openai` (chat-completions), `responses`
(OpenAI Responses), `gemini` (genai), `invocations` (Databricks raw serving, listing only). `options.wire:
"serving"` is not a wire: it is **`Surface`** (enum: `serving` = workspace serving endpoints; `ai-gateway` is
refused) and keeps its JSON key.

**T11b `Identity`** (enum, `providers`; unchanged values): `user` (a person's sign-in: an `oauth` refresh, a `pat`,
a `key`, or a `cli` login), `sp` (the paired service principal). A profile that is not a paired Databricks row has
exactly one identity, `user`.

### 1.3 Credentials

**T19 `Credential`** — metadata of one stored credential; **never** the value. Derived on read from the vault
record and the registry; not persisted on its own.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `name` | `SecretName` | Req | vault name, or the `auth.env` name for an env-only key |
| `login` | `LoginID` | Req | parent |
| `identity` | `Identity` | Req | whose credential |
| `auth` | `AuthType` | Req | copied from the profile |
| `source` | `CredSource` (T20) | Req | where it resolves from today |
| `present` | `bool` | Req | a value exists at `source` |
| `fp` | `CredFP` | Opt | generation; empty when absent |
| `set_at` | `time.Time` | Opt | vault write time |
| `len`, `prefix`, `label` | `int`, `string`, `string` | Opt | display hints already stored (`vault.Record`) |

Replaces: `vault.SecretMeta` (`vault/store.go:276`), `providers.AuthState` and `ProviderStatus`
(`authstate.go:17-86`). `vault.Record` (`ct`, `kid`, …) stays the storage row; its `verified_at` and
`verify_status` fields move to `LoginState` (T29).

Secret naming (T8) by case:

| Case | Name | Holds |
| --- | --- | --- |
| `oauth` | `<PROVIDER>_<PROFILE>_OAUTH` | JSON `SealedOAuth` (T21) |
| `m2m` (own row or paired SP) | `<PROVIDER>_<PROFILE>_M2M` | client secret |
| `m2m` cached access token | `<PROVIDER>_<PROFILE>_M2M_ACCESS` | minted access token |
| `pat` | `<PROVIDER>_<PROFILE>_PAT` | the token |
| `key` | `<PROVIDER>[_<PROFILE>]_KEY`, else `auth.env` | the key |
| proxy router secret | `CLAUDE_CODE_ROUTER_SECRET` | HMAC root for session tokens; never leaves the harness |
| editor client token | `HARNESS_PROXY_CLIENT_<NAME>` | SHA-256 of a `cck_` token (hash only) |
| agent own-login tokens | `CLAUDE_CODE_OAUTH_TOKEN`, `COPILOT_GITHUB_TOKEN`, `OPENCODE_API_KEY` | vendor-named; handed only to their own agent (`secrets.go:19`) |
| capability secret | the name the capability declares (T44) | any non-route, non-internal value |

**T20 `CredSource`** (enum): `vault` (sealed record), `env` (process env under the canonical or `auth.env` name),
`file` (`auth.file`; replaces spelling `auth.file`), `command` (`auth.command`), `cli` (the agent's own store),
`none` (no credential needed, or none found — `present` tells which; replaces `missing`).

**T21 `SealedOAuth`** (`providers.oauthValue`, vault-only payload): `refresh string` (Opt), `access string` (Opt),
`sealed int64` unix nanos (Opt). Unchanged; listed so the vault value has a named schema.

**T21b `SealedAccess`** (`providers.clientAccess`, `authtype.go:659-662`; the value under `…_M2M_ACCESS`): `access
string` (Req; the minted token), `bind string` (Req; a hash tying it to the host, client id and client secret, so
a token minted for another secret is never served). Unchanged.

**T22 `TokenState`** — the cached access token's facts for one identity (no token bytes).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `auth` | `AuthType` | Req | what minted it |
| `exp` | `time.Time` | Opt | `exp` claim; absent for a non-JWT token |
| `minted_at` | `time.Time` | Req | when this record was written |
| `phase` | `TokenPhase` | derived, not stored | `fresh` (more than the stale window left), `stale` (inside the stale window ≤ 20 min: served, refresh started), `expired` (inside the last minute or past `exp`: callers wait on a refresh) |

Replaces: `tokenExpiryRecord{schema, exp, method}` and its two files per profile (`<profile>.json`,
`<profile>.sp.json`); `cacheState` miss/fresh/stale (`creds.go:36-42`) as the in-memory twin of `phase`.

**T23 `SessionClaims`** (`proxy.SessionClaims`, wire only; token = `cct_<base64url(claims)>.<base64url(HMAC)>`):

| Claim | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `p` | `[]ProfileID` | Req, ≥1 | profiles whose `/p/<profile>/` routes the token may call |
| `f` | `ProfileID` | Opt | failover profile |
| `pid`, `s` | `int`, `string` | Req | bound process id and its start stamp; the token dies with the process |
| `iat`, `exp` | `int64` unix | Req | issue and expiry (TTL 365 d; the process binding is the real limit) |
| `n` | `TokenID` | Req | nonce |
| `fz` | `[]ProfileID` | Opt | confinement fence |
| `fo` | `bool` | Opt | explicitly unconfined |
| `a` | `AgentID` | Opt, **new** | agent the token was minted for; attribution only (D8) |
| `d` | dispatch id | Opt, **new** | dispatch the token was minted for; attribution only (D8) |

**T24 `ProxyTokenKind`** (enum): `router_secret` (machine-wide; daemon and launcher only, never a child),
`session` (`cct_…`, per run), `client` (`cck_…`, long-lived editor token, hash in vault).

**T25 `Exposure`** (enum) — what kind of credential the child process can read for its route:

| Value | Meaning |
| --- | --- |
| `session_token` | only a `cct_` token scoped to the route's profile(s); the upstream credential stays in the proxy |
| `own_login` | the agent's own stored sign-in (`auth.type: cli`); the harness hands over nothing |
| `real_credential` | the upstream credential itself is in the child's env or reachable through a helper command |
| `none` | the route needs no credential |

### 1.4 Reachability

**T26 `Reach`** (enum, the one status for logins and routes):

| Value | Meaning | Condemns the credential | Row is in the Inventory |
| --- | --- | --- | --- |
| `ok` | proven usable within its lifetime | no | yes |
| `unverified` | a credential is present; nothing fresh proves or disproves it | no | yes, flagged |
| `unreachable` | transport failure, timeout or 5xx on the last check | no | yes, flagged |
| `held` | rate-limited, quota-exhausted or cooling until `held_until` | no | yes, flagged with the time |
| `needs_login` | no credential, or one only an interactive sign-in can restore | yes | no |
| `rejected` | the upstream refused a present credential (401/403/invalid token) | yes | no |
| `unserved` | route only: a fresh listing lacks the model, or its endpoint is gone or not ready | no | no |

**T27 `Reason`** (enum, the typed cause; replaces matching error text):

| Value | Under status | Meaning |
| --- | --- | --- |
| `no_credential` | `needs_login` | nothing stored at any source |
| `refresh_dead` | `needs_login` | refresh token missing, expired or revoked |
| `http_401`, `http_403` | `rejected` | upstream status |
| `invalid_token` | `rejected` | Databricks 400 `"Invalid Token"` |
| `transport` | `unreachable` | dial, DNS, TLS or timeout |
| `http_5xx` | `unreachable` | upstream server error |
| `http_429` | `held` | rate limit; `held_until` from `Retry-After` |
| `quota` | `held` | plan or model quota denied until reset |
| `not_listed` | `unserved` | fresh listing lacks the model |
| `not_ready` | `unserved` | listed, state not `ready` |
| `gone` | `unserved` | endpoint not found / deprecated at run time |
| `vault_locked` | `unverified` | the vault could not be read; says nothing about the login |
| `never_checked` | `unverified` | no record |
| `expired_proof` | `unverified` | a record exists, past `valid_until` or for another `fp` |

**T28 `Proof`** (enum, what established the status): `mint` (a token mint or refresh), `listing` (an authenticated
catalog GET), `live` (a real model request answered), `request` (a real model request failed), `local` (a local
presence check of an agent's own sign-in; no network), `none`.

**T29 `LoginState`** — the one record per login. Persisted (section 2, row C1).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | Req | 1 |
| `login` | `LoginID` | Req | key; equals the file's `<provider>/<profile>` path |
| `serving` | `Identity` | Req | identity a default request uses now (`sp` when a paired SP is present, else `user`) |
| `identities` | `map[Identity]IdentityState` | Req, ≥1 | per-identity health |
| `routes` | `map[RouteID]RouteState` | Opt | observed route rows under this login; absent row = inherit the login |

Top-level reach of a login = `identities[serving].status`.

**T30 `IdentityState`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `status` | `Reach` | Req | any value except `unserved` |
| `reason` | `Reason` | Req unless `ok` | |
| `proof` | `Proof` | Req | |
| `checked_at` | `time.Time` | Req | when `status` was established |
| `valid_until` | `time.Time` | Req | end of trust (lifetime rule below) |
| `since` | `time.Time` | Opt | first time the current non-`ok` status was seen (kept across re-checks) |
| `held_until` | `time.Time` | only with `held` | |
| `fp` | `CredFP` | Opt | generation the status is about |
| `http_status` | `int` | Opt | last upstream status |
| `token` | `TokenState` (T22) | Opt | cached access token facts |

**T31 `RouteState`** — one row per route that has been observed.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `status` | `Reach` | Req | `ok`, `unserved`, `held`, `unreachable`, `rejected` (model-level 403) |
| `reason`, `proof`, `checked_at`, `valid_until`, `held_until`, `http_status` | as T30 | as T30 | |
| `tools` | `*bool` | Opt | the probe's tool-call result, when known |

**The one lifetime rule.** A status is trusted while `now < valid_until` **and** `fp` equals the credential's
current fingerprint; otherwise it reads as `unverified` / `expired_proof`. It is never read as `ok` and never as
dead. `valid_until = checked_at + TTL(status)`:

| Status | TTL | Today's values it replaces |
| --- | --- | --- |
| `ok` | 15 min, capped at `token.exp` | `verdictOKTTL` 15 min |
| `unreachable` | 30 s | `verdictOtherTTL` 30 s; "unreachable is never cached" (`keys.go:240`) |
| `held` | until `held_until` | `Cooling`, `ModelDead`, `ExhaustedUntil` |
| `needs_login`, `rejected` | 10 min (D1) | `loginSuppress` 10 min, `authMarkTTL` 6 h, vault `probeTTL` 6 h, `verdictOtherTTL` 30 s |
| `unserved` | listing `fetched_at` + 24 h | `served.CacheTTL` |

A new sealed credential changes `fp`, which invalidates every status at once (today: `clearLoginMark`,
`ClearProviderAuth`, the `Set` stamp check in `liveLoginMark`). A credential with no fingerprint (an
`auth.command` key) never reuses an `ok` — it reads `unverified` on the next check, as today (`VerifiedOK`
requires a non-empty `fp`, `router/state.go:100-105`); its other statuses hold until `valid_until`.

**T32 `ReachError`** (`providers`; an `error`): `Status Reach`, `Reason Reason`, `HTTPStatus int`, `RetryAfter
time.Duration`, `Login LoginID`, `Err error` (wrapped). `Classify(err) ReachError` is the single classifier.
Replaces: `AuthVerdict` + `Verdict(err)`, `ErrNeedsLogin`/`loginRequiredError`, `catalogStatusError.rejected()`,
`ProbeCredential`'s string match on `connection refused` / `no such host`, `IsInvalidTokenResponse`, and the
`AuthReason` string on `retry.Error` (the orchestration area's `retry.Kind` keeps `auth`; it reads `Status`).

**T33 `ServedModel` / `Served`** (`I/routing/served`; file unchanged, one field typed):

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `Served.schema` | `int` | Req | 1 → 2 (D-free: `ready` decode accepts both spellings) |
| `Served.profile` | `ProfileID` | Req | |
| `Served.fetched_at` | `time.Time` | Req | |
| `Served.models[]` | `ServedModel` | Req | |
| `ServedModel.id` | `ModelID` | Req | |
| `ServedModel.task` | `string` | Opt | e.g. `llm/v1/chat` |
| `ServedModel.ready` | `Ready` | Opt | enum `ready`, `not_ready`, `unknown`; decode maps `"READY"` → `ready`, `""` → `unknown`, anything else → `not_ready` |
| `ServedModel.api_types` | `[]Wire` | Opt | |
| `ServedModel.model_class`, `context`, `output` | `string`, `int`, `int` | Opt | |

`Ready` has two named predicates so the two existing rules stop disagreeing silently: `Usable()` = `ready` or
`unknown` (today's `IsReady`, used to accept a route); `Proven()` = `ready` only (today's `ReadyChat`, used to
build menus and catalogs). `Listing` phase (derived): `cold` (no file), `fresh` (< 24 h), `stale`.

**T34 `Inventory`** — the closed list of routes usable now. Derived (never the source of truth); printed as a wire
document.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | Req | 1 |
| `at` | `time.Time` | Req | when it was computed |
| `logins` | `[]InventoryLogin` | Req | every registry login with its `Reach` (dead ones included, so absence is explained) |
| `routes` | `[]InventoryRow` | Req | only rows whose status is `ok`, `unverified`, `unreachable` or `held` |

`InventoryLogin`: `login LoginID`, `status Reach`, `reason Reason`, `auth AuthType`, `serving Identity`,
`valid_until time.Time`, `fix string` (the command that restores it, from `providers.LoginCommand`).

**T35 `InventoryRow`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `id` | `RouteID` | Req | |
| `agent`, `provider`, `profile`, `model` | T1, T3, T4, T6 | Req | the id's parts |
| `status` | `Reach` | Req | route status, else the login's |
| `reason` | `Reason` | Opt | |
| `wire` | `Wire` | Req | dialect this agent uses for this model on this profile (`providers.WireFor`) |
| `endpoint` | `EndpointKind` | Req | enum: `proxy`, `direct`, `team` (a scoped proxy `<team>[:<id>]`), `url` (an explicit https URL) — the default for this agent on this row |
| `exposure` | `Exposure` | Req | what the child would hold |
| `alias` | `string` | Opt | alias this model fills on the profile (`opus`, `sonnet`, `haiku`, `fable`) |
| `context` | `int` | Opt | window |
| `billing` | `Billing` | Opt | enum `subscription`, `credits`, `free` (`router/state.go:40-44`); owned by the routing area, carried so a row says what using it costs |

Construction (pure function, no network): for each registry `Profile` × each `AgentID` that serves it
(`agent.Serves`, `LoginServes`; external agents never get `anthropic` rows) × each model (fresh `Served` listing
when one exists, else the profile's `models` map and the agent's menu) → one row, status from `RouteState` if
trusted, else from the login. Replaces: `agent.ModelRoute` rows of `gateway resolve --all-profiles`, `router.Candidate`
pre-filters, `Entry.Unserved`, `DatabricksUsable`.

**T36 `Miss`** — why a requested route is not in the Inventory: `want RouteQuery` (`agent` Req; `provider`,
`profile`, `model` Opt), `kind MissKind`, `reason Reason`, `nearest []RouteID` (≤ 5, same agent first, then same
provider). `MissKind` (enum): `unknown_agent`, `unknown_profile`, `not_served_by_agent` (the agent cannot run on
that login at all), `login_dead` (`needs_login`/`rejected`), `model_unserved`, `model_unknown` (no spelling
resolves), `prefixed` (a `<profile>:<model>` string). Replaces `UnacceptedKind` (`prefixed`, `unserved`, `cold`,
`unknown`) and `UnacceptedError.Nearest`; `cold` is no longer a miss — it is an Inventory row with status
`unverified`.

**Checking a stage's route.** `Inventory.Check(q RouteQuery) (InventoryRow, *Miss)`:

1. Fill omitted keys from the stage's own overlay only (parent plan 1.4), then resolve aliases to a `ModelID`.
2. Look up the `RouteID`. Found with `ok` → accept. Found with `unverified`, `unreachable` or `held` → accept and
   attach the status as a note on the dry-run line (today: cold listing = note, `providers.md` → Routing precedence).
3. Not found → `Miss` with nearest ids; the stage fails at decode, before anything runs (today's `errUnserved`,
   R8). Whether `login_dead` also fails at decode or stays a run-time preflight finding is D4.

**T37 `route.Resolved`** (parent plan Interface 1; fields this area needs on it): `agent AgentID`, `runner RunnerID`,
`provider`, `profile`, `model`, `identity Identity`, `account string`, `endpoint string` + `EndpointKind`, `wire
Wire`, `effort`, `exposure Exposure`, `id RouteID`. `EnvNames()` is specified in 1.7.

### 1.5 Capability

**T38 `Capability`** (`I/platform/capability`, stdlib only) — one thing an agent may use, declared once, rendered
for any vendor.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `id` | `CapabilityID` | Req | `<kind>:<name>` |
| `kind` | `Kind` (T39) | Req | must equal the id's prefix |
| `title` | `string` | Opt | one line for listings |
| `agents` | `[]AgentID` | Opt | agents it applies to; empty = all that can carry the kind |
| `runners` | `[]RunnerID` | Opt | runners that can carry it; empty = `cli` only for `mcp`, `skill`, `plugin` (pi runs `--no-mcp --no-skills --no-extensions`), both for `cli`, `api`, `source` |
| `access` | `Access` (T42) | Req | strongest effect of using it |
| `env` | `[]EnvName` | Opt | non-secret names the child needs passed through or set |
| `secrets` | `[]SecretRef` (T44) | Opt | secrets it needs, by name |
| `cli` / `mcp` / `skill` / `api` / `plugin` / `source` | one of T40 | exactly the one matching `kind` | how it is invoked |

**T39 `Kind`** (enum):

| Value | Meaning |
| --- | --- |
| `cli` | a command on PATH the agent may run through its shell tool |
| `mcp` | an MCP server (local process or remote) |
| `skill` | a `SKILL.md` directory the agent may load |
| `api` | an HTTP API the agent calls itself |
| `plugin` | a vendor-native extension (Claude plugin, opencode plugin, Pi package) |
| `source` | a work-item source: lists items and marks one done |

**T40 invocation blocks** (exactly one per capability):

| Block | Fields (Go type, req) | Meaning |
| --- | --- | --- |
| `cli` | `command string` (Req), `args []string` (Opt), `check []string` (Opt) | binary name or absolute path; `check` is an argv that exits 0 when installed (doctor) |
| `mcp` | `transport Transport` (Req), `command string` + `args []string` (stdio), `url string` (http/sse), `headers map[string]string` (Opt; a value may be `@secret:<NAME>`), `tools []ToolSpec` (Opt), `approve bool` (Opt) | one server; `approve` pre-approves its tools where the vendor has such a switch |
| `skill` | `path string` (Req) | directory containing `SKILL.md`, absolute or relative to the config dir |
| `api` | `base_url string` (Req), `auth_header HeaderStyle` (Opt), `docs string` (Opt) | endpoint and how its secret is sent |
| `plugin` | `agent AgentID` (Req), `ref string` (Req), `version string` (Opt) | vendor-specific reference (package name, marketplace id) |
| `source` | `sync []string` (Req), `done []string` (Req) | `sync` argv prints one JSON object per line with `id` and `title`; `done` argv gets the item id appended |

**T41 `Transport`** (enum): `stdio` (spawned process), `http` (streamable HTTP), `sse` (legacy server-sent events).

**T42 `Access`** (enum): `read` (no effect outside the process), `write` (changes files or remote state, can be
undone or repeated), `destructive` (deletes or cannot be undone). A stage's `readOnly: true` is satisfied only by
capabilities whose `access` is `read`; that is reported in `--dry-run`, not refused (D9).

**T43 `ToolSpec`**: `name string` (Req), `access Access` (Req), `idempotent bool` (Opt). Renders to MCP tool
annotations `readOnlyHint`, `destructiveHint`, `idempotentHint` on servers the harness itself provides; for
third-party servers it is documentation and the input to `Capability.access`.

**T44 `SecretRef`**: `env EnvName` (Req; the variable the consumer reads), `name SecretName` (Opt; vault name,
default = `env`). Same meaning as today's vault env `@secret` / `@secret:<NAME>` (`providers/secrets.go:72-82`).
A ref naming a route secret or an internal name resolves to nothing, as today (`ResolveCustomEnv`,
`InternalSecretName`, `RouteSecretGuard`): existing behaviour, reused unchanged.

**T45 `capability.Set`** — the registry. Document: `{"schema": 1, "capabilities": {"<CapabilityID>": Capability |
null}}`. `Load(defaults, overlay []byte) (Set, error)`: built-ins from `I/assets/capabilities/defaults.json`, then
the vault overlay; an overlay entry **replaces the row with the same id whole**, `null` removes it — the rule
`providers` uses (`~/.claude/rules/providers.md` → Providers). `Set.For(ids []CapabilityID, agent AgentID)
([]Capability, []Skip)`; `Skip{id, why}` where `why` is `unknown_id`, `agent_excluded` (not in `agents`) or
`kind_unsupported` (the vendor cannot carry the kind, e.g. `mcp` under pi's `--no-mcp`).

Built-in rows that exist as wiring today: `mcp:web_search` (`dev/configure/home.go:46-60`), `cli:gh`, `cli:rtk`
(shim dir, pi only), `skill:<name>` per `skills/<name>/`, `source:plan` (`plans.Ready` / `plan task --done`).

### 1.6 Vendor configuration

**T46 `vendorcfg.Config`** — the neutral configuration (`I/platform/vendorcfg`).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `model` | `Model` | Opt | what to ask for |
| `mcp` | `map[string]MCPServer` | Opt | key = server name (the `<name>` of an `mcp:` capability) |
| `hooks` | `[]Hook` | Opt | |
| `permissions` | `Permissions` | Opt | |
| `env` | `map[EnvName]string` | Opt | non-secret env the vendor file itself sets; a secret is always `@secret:<NAME>` or an env-name reference, never a value |
| `agents` | `[]AgentDef` | Opt | sub-agent definitions |
| `skills` | `[]string` | Opt | skill directories |
| `extras` | `map[string]any` | Opt | vendor-only keys, `"<vendor>.<dotted.key>"`, returned on a same-vendor round trip |

| Sub-type | Fields | Notes |
| --- | --- | --- |
| **T47 `Model`** | `id ModelID`, `effort string`, `provider_name string` (the vendor's name for our endpoint, e.g. `claude-code`), `base_url string`, `wire Wire`, `key_env EnvName` (the variable holding the token), `headers map[string]string`, `context int` | `key_env` names a variable; the codec never writes a credential |
| **T48 `MCPServer`** | `transport Transport`, `command string`, `args []string`, `url string`, `env map[EnvName]string`, `headers map[string]string`, `approve bool`, `enabled *bool`, `timeout int` s | from `Capability.mcp` |
| **T49 `Hook`** | `event string` (one of the 12 events in A2), `matcher string`, `command string`, `timeout int` s, `async bool` | the hooks area owns the event enum; listed here as carried data |
| **T50 `Permissions`** | `mode PermMode`, `allow []string`, `deny []string`, `ask []string`, `sandbox Sandbox`, `network *bool` | `PermMode` enum: `default`, `accept_edits`, `plan`, `bypass`; `Sandbox` enum: `read_only`, `workspace_write`, `full_access` |
| **T51 `AgentDef`** | `name string`, `description string`, `model string` (alias or `inherit`), `agent AgentID`, `profile ProfileID`, `effort string`, `tools []string`, `uses []CapabilityID`, `max_turns int`, `prompt string` (the Markdown body) | from `agents/<name>.md` frontmatter (A4) |

**T52 `Codec`** — one per vendor.

```go
type Codec interface {
    Vendor() AgentID                 // "pi" is the one RunnerID that also has a codec
    Files() []FileSpec
}
type Decoder interface { Decode(files map[string][]byte) (Config, Report, error) }
type Encoder interface { Encode(c Config, base map[string][]byte) (map[string][]byte, Report, error) }
```

`For(vendor) (Codec, bool)`; `Convert(from, to, in, base)` needs `from` to be a `Decoder` and `to` an `Encoder`.
Every codec is an `Encoder`; `pi` is not a `Decoder` (its files are generated per run and never read back).
`Encode` splices into `base`, so content outside managed blocks and unknown keys survive.

**T53 `FileSpec`**: `key string` (map key, e.g. `config`), `path string` (template with `{home}`, `{config}`,
`{rundir}`), `format Format`, `owner FileOwner`, `delivery Delivery`, `holds []Section` (which `Config` fields
live there: `model`, `mcp`, `hooks`, `permissions`, `env`, `agents`, `skills`).

**T54 `Format`** (enum): `json`, `jsonc` (JSON with comments and trailing commas), `toml`, `yaml`, `mdfm`
(Markdown with YAML frontmatter), `text` (instructions Markdown, carried verbatim).

**T55 `FileOwner`** (enum): `harness` (we write the whole file), `shared` (we own marked blocks or named keys; the
rest is the user's), `vendor` (the vendor CLI owns it; we change it only through the vendor's own command, or
never), `user` (hand-edited; decode only — `settings.json`, hard rule 1).

**`Delivery`** (enum): `file` (committed through `agentconfig.CommitFile` with backup and revert), `argv` (passed
as command-line overrides, nothing written), `env` (whole document in one env var), `rundir` (written into a
private per-dispatch directory, 0700).

**T56 `Report`**: `items []Loss`. **`Loss`**: `vendor AgentID`, `path string` (config path such as
`hooks[2]` or `permissions.ask`), `kind LossKind`, `detail string`. **`LossKind`** (enum):

| Value | Meaning |
| --- | --- |
| `dropped` | the target has no place for it; it was left out |
| `degraded` | written in a weaker form (named in `detail`) |
| `extra` | a vendor-only key kept under `extras`, not portable |
| `not_written` | the target file's owner is `vendor` or `user`; the change is printed as a patch, not written |
| `comment_lost` | comments or formatting could not survive the transcode |

`Report` informs and never refuses.

**T57 Vendor files** (verified paths; `~` = home):

| Vendor | File | Format | Owner | Delivery | Holds |
| --- | --- | --- | --- | --- | --- |
| claude | `~/.claude/settings.json` | json | user | — (decode only) | model, hooks, permissions, env |
| claude | `state/harness/overlay-<profile>[-user\|-proxy].json` (`--settings`) | json | harness | file | model, env, `apiKeyHelper` |
| claude | `~/.claude.json` | json | vendor | via `claude mcp add-json` (`dev/configure/home.go:151`) | mcp |
| claude | `agents/<name>.md`, `skills/<name>/SKILL.md` | mdfm | user | — (read in place) | agents, skills |
| codex | `~/.codex/config.toml` (`paths.CodexConfigPath`) | toml | shared (managed blocks) | file (interactive), argv `-c key=value` (headless, `codex.go:275-279`) | model, mcp, permissions, env |
| codex | `~/.codex/hooks.json` (`driver/codex/render.go:281`) | json | harness | file | hooks |
| codex | `~/.codex/agents/<name>.toml`, `~/.codex/AGENTS.md` (`agentconfig/project/targets.go:31`) | toml, text | harness | file | agents |
| codex | `~/.codex/auth.json` | json | vendor | never | own login |
| copilot | `~/.copilot/settings.json`, `~/.copilot/mcp-config.json`, `~/.copilot/hooks/claude-code-harness.json` (`driver/copilot/home.go:235-244`) | json | shared (settings, mcp), harness (hooks) | file | model+permissions, mcp, hooks |
| copilot | `~/.copilot/agents/<name>.md`, `~/.copilot/copilot-instructions.md` (`agentconfig/project/targets.go:32-33`) | mdfm, text | harness | file | agents |
| copilot | `~/.copilot/config.json` | json | vendor | never | own login |
| gemini | `~/.gemini/antigravity-cli/settings.json`, `~/.gemini/config/mcp_config.json`, `~/.gemini/config/hooks.json` (`driver/gemini/settings.go:414-423`) | json | shared | file | model+permissions, mcp, hooks |
| gemini | `~/.gemini/agents/<name>.md`, `~/.gemini/GEMINI.md` | mdfm, text | harness | file | agents |
| opencode | overlay dir `opencode.json` + `tui.json` (`cli.json` under opencode v2; `agentconfig/opencode.go:30-41`; decoded as jsonc) | json | harness | file via `OPENCODE_CONFIG`; `env` via `OPENCODE_CONFIG_CONTENT` for paired runs | model, mcp, permissions |
| opencode | `~/.config/opencode/agents/<name>.md`, `~/.config/opencode/AGENTS.md` (`targets.go:34-35`) | mdfm, text | harness | file | agents |
| pi | `{rundir}/models.json`, `{rundir}/settings.json` (`driver/pi/config.go:357-362`) | json | harness | rundir | model only (pi runs `--no-mcp --no-skills --no-extensions`) |

**Format transcoding.** `Parse(Format, []byte) (map[string]any, error)`, `Marshal(Format, map[string]any)`,
`Transcode(from, to, []byte) ([]byte, Report, error)`. Rules:

| From → to | What cannot be carried | Reported as |
| --- | --- | --- |
| jsonc/toml/yaml → json | comments | `comment_lost` |
| json → toml | `null` values (TOML has none) | `dropped` per key |
| json → toml | arrays mixing tables and scalars | `degraded` (inline form) or `dropped` |
| toml → json | datetime values | `degraded` (RFC3339 string) |
| toml ↔ json | integer vs float | kept: decode with `json.Number`, so `1` and `1.0` stay apart |
| yaml → any | anchors, tags, non-string keys | `degraded` (expanded / stringified) |
| any → any | key order | not reported; same-format round trip is byte-identical because `Encode` splices into `base` instead of re-marshalling |

**What cannot be carried between vendors.**

| Config part | Limit | Reported as |
| --- | --- | --- |
| `hooks` | events differ per vendor; a decision `ask` exists only on claude (codex, copilot: ask → deny; gemini: `deny`/`continue`; A2) | `degraded` / `dropped` per hook |
| `permissions` | claude has rule lists; codex has `approval_policy` + `sandbox_mode`; others a mode string | rule lists `dropped`, mode `degraded` to the nearest `PermMode`/`Sandbox` |
| `mcp` | pi carries none; `approve` exists only where the vendor has a trust switch; `sse` not accepted everywhere | `dropped` / `degraded` |
| `mcp` on claude | lives in `~/.claude.json` (vendor-owned) | `not_written` (applied by `claude mcp add-json`) |
| `agents` | `tools` names are vendor tool names; `max_turns` is claude-only | `degraded` (unknown tool names dropped by name) |
| `model.key_env` | claude uses an `apiKeyHelper` command, not an env name | `extra` (`claude.apiKeyHelper`) |
| `env` | codex and pi have no plain env block in the files we own | `dropped`; the value goes into the child env instead (1.7) |
| anything else | vendor-only keys | `extra` |

### 1.7 Child environment

**T58 `EnvPlan`** — the computed environment of one child: `vars []EnvVar` (sorted by name), `absent []EnvName`
(names the plan guarantees are not set). **T59 `EnvVar`**: `name EnvName`, `source EnvSource`, `secret bool` (the
value is a credential or token; printed as `<redacted: N bytes>`), `from string` (the id that asked for it: a
`RouteID`, a `CapabilityID`, an overlay key, or a constant name). **T60 `EnvSource`** (enum):

| Value | Meaning |
| --- | --- |
| `base` | fixed process basics inherited as is: `PATH`, `HOME`, `USER`, `SHELL`, `LANG`, `LC_*`, `TERM`, `TMPDIR`, `PWD` |
| `route` | set from `route.Resolved`: endpoint, token variable, vendor routing knobs |
| `capability` | named by a capability's `env` or `secrets` |
| `harness` | dispatch marks and child overlay: dispatch id and depth (`proc.DispatchIDEnv`, `proc.DispatchDepthEnv`), `COWORKER_OVERLAY`, `CODEMODE`, the rtk quiet names, the memory origin name |
| `overlay` | overlay `set`, `--env`, agent-record `launch.env` |
| `keep` | `--keep-env` / overlay `keep` / `HARNESS_KEEP_ENV` |

**The function.** `ChildEnv(r route.Resolved, caps []capability.Capability, in Inputs) EnvPlan`, where `Inputs` =
the parent's base names, overlay `set`/`unset`/`keep`, and the minted session token. It is
`base ∪ RouteEnv(r) ∪ ⋃ CapEnv(c) ∪ harness ∪ overlay ∪ keep`, minus overlay `unset`. Today's deny scrub
(`agent.EnvSpec.Environ`, `proc.Scrub*`) keeps running; `ChildEnv` is the expected set a doctor row compares
against (parent plan Phase 5).

`RouteEnv(r)` — exactly which credential the child may see:

| Agent | Proxied (`endpoint` `proxy`/`team`) | Direct (`endpoint` `direct`/`url`) | Own login (`auth.type: cli`) |
| --- | --- | --- | --- |
| claude | `ANTHROPIC_BASE_URL` (loopback `/p/<profile>`), `ANTHROPIC_CUSTOM_HEADERS`, `HARNESS_PROXY_API_KEY` = `cct_` token; helper `resolve --secret --proxy`. Exposure `session_token` — **plus `HARNESS_VAULT_KEY` today** (D2) | `ANTHROPIC_BASE_URL` (if not the default), `ANTHROPIC_CUSTOM_HEADERS`; helper `resolve --secret --profile <p>` returns the credential on request. Exposure `real_credential` (via helper) | vendor store or `CLAUDE_CODE_OAUTH_TOKEN`. Exposure `own_login` |
| codex | `HARNESS_CODEX_API_KEY` = `cct_` token (named by `env_key`), header vars `CLAUDE_CODE_CODEX_HDR_*`. `session_token` | `HARNESS_CODEX_API_KEY` = the upstream credential. `real_credential` (D3) | `~/.codex/auth.json`; nothing set. `own_login` |
| copilot | `COPILOT_PROVIDER_BASE_URL`, `COPILOT_PROVIDER_TYPE`, `COPILOT_PROVIDER_WIRE_API`, `COPILOT_PROVIDER_MODEL_ID`, `COPILOT_PROVIDER_BEARER_TOKEN` = `cct_` token. `session_token` | same names, the token variable holds the upstream credential. `real_credential` (D3) | `COPILOT_GITHUB_TOKEN` / `GH_TOKEN`. `own_login` |
| gemini | `AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_WIRE_PROTOCOL`, `AGY_LLM_GATEWAY_MODELS`, `AGY_LLM_GATEWAY_TIER_*`, `AGY_LLM_GATEWAY_HEADERS`, `AGY_LLM_GATEWAY_API_KEY` = `cct_` token. `session_token` | not available (refused today) | agy's own store. `own_login` |
| opencode | `OPENCODE_CONFIG` (or `OPENCODE_CONFIG_CONTENT`), `HARNESS_OPENCODE_API_KEY` = `cct_` token (read as `{env:…}`). `session_token` | `HARNESS_OPENCODE_API_KEY` = the upstream credential. `real_credential` (D3) | `OPENCODE_API_KEY` or opencode's `auth.json`. `own_login` |
| pi (runner) | `PI_CODING_AGENT_DIR`, `HARNESS_PROXY_API_KEY` = `cct_` token (read as `$HARNESS_PROXY_API_KEY` in `models.json`). `session_token` | not available (refused today) | none (pi has no login) |

Never in a child of an external agent, whatever the route: `HARNESS_VAULT_KEY`, `CLAUDE_CODE_ROUTER_SECRET`,
`ANTHROPIC_API_KEY`/`ANTHROPIC_KEY`, any other profile's `CredentialNames`, another agent's `OwnLoginEnv` (today's
scrub, `envscrub.go:45-123`).

`CapEnv(c)` = `c.env` (source `capability`, not secret) ∪ `c.secrets[].env` (source `capability`, secret). A secret
is resolved by the launcher from the vault and set in the child's env under `env`; it is not written into any
vendor file (D7).

`Resolved.EnvNames()` = the names of `RouteEnv(r)`; it carries names only.

## 2. Carrier table

| # | Artifact | Path pattern | Format | Why this format | Single writer | Readers | Schema key |
| --- | --- | --- | --- | --- | --- | --- | --- |
| C1 | Login state (T29) | `state/harness/access/login/<provider>/<profile>.json` | JSON | machine-written state, rewritten whole, one atomic rename | `providers.StoreReach` (called by mint/refresh, probe, proxy response classification) | router pick, preflight, doctor, status line, proxy errors, `Inventory` | `schema` = 1; registered `login-state` (Kind `cache`: a mismatch is a miss) |
| C2 | Served models (T33) | `state/harness/preflight/served-<profile>.json` (unchanged) | JSON | machine-written cache | `served` cache writer (listing refresh) | `Inventory`, `AcceptModel`, catalogs | `schema` 1 → 2; registered `served-models` |
| C3 | Credentials, sealed | `state/vault.db` bucket `secrets` | bbolt (existing store) | queried, sealed, transactional; a vendor-neutral store already exists | `vault.Store` / `vault.UpdateSealed` | `providers.Credential`, proxy | vault `schemaVersion` 8 → 9 only if D5's rename migrates stored rows |
| C4 | Provider overlay | `state/vault.db` bucket `overlay`, key `providers` | JSON document | human-authored through `configure`/`vault` verbs, replaced by name | `providers` overlay writer | `providers.Load` | `schema` inside the document (add: 1) |
| C5 | Capability overlay | `state/vault.db` bucket `overlay`, key `capabilities` | JSON document | same rule and same store as C4, so one replace-by-id implementation | `capability` overlay writer (`vault set capabilities …`) | `capability.Load` | `schema` = 1; registered `capability-overlay` (Kind `store` row probes the vault) |
| C6 | Capability defaults | `I/assets/capabilities/defaults.json` (embedded) | JSON | machine-read built-ins, diffable in review | repo commit | `capability.Load` | `schema` = 1 |
| C7 | Provider defaults | `I/assets/providers/defaults.json` (embedded, unchanged) | JSON | as C6 | repo commit | `providers.Load` | add `schema` = 1 |
| C8 | Inventory (T34) | none on disk; `claude-code gateway resolve --all-profiles --format json` | JSON (wire) | derived from C1, C2, C4; persisting it would be a fifth store of the same fact | `router.Inventory()` | dispatch decode, `--dry-run`, doctor | `schema` = 1; registered Kind `wire` |
| C9 | Session token (T23) | none on disk; header/env value `cct_…` | signed compact JSON | must be verifiable by the proxy without a store | `proxy.SignSessionToken` | proxy | versioned by the HKDF label `… session token v1` |
| C10 | Editor client token | vault `secrets`, `HARNESS_PROXY_CLIENT_<NAME>` (hash) | bbolt | as C3 | `MintClientToken` | proxy | vault schema |
| C11 | Vendor files (T57) | per vendor | JSON / JSONC / TOML / Markdown+YAML | whatever the vendor reads; TOML only for codex | the vendor's `Codec.Encode` → `agentconfig.CommitFile` | the vendor CLI | vendor-defined; our managed blocks carry the existing banner |
| C12 | Env plan (T58) | none on disk; `agents dispatch --dry-run` and a doctor row | JSON (wire) | names only, computed per run | `agent.ChildEnv` | dry-run, doctor | `schema` = 1; registered Kind `wire` |
| C13 | Reach history (optional, D6) | the existing `state/harness/audit.jsonl` (`platform/audit/audit.go:72`), one new action per status change | JSONL | append-only log that already exists; a second log file would split one history | `audit.Log` | doctor, humans | the audit log's own registered version |

Retired by C1 (one release reading both, then removed): `state/harness/cache/login-state/<profile>.json`,
`state/harness/cache/token-expiry/<profile>[.sp].json`, `quota.json` fields `auth_reason`, `auth_at`, `verified`,
`unserved`, `model_dead`, `cooling`, and vault record fields `verified_at`, `verify_status`. `quota.json` keeps
quota (`used_pct`, `window`, `resets_at`, `exhausted_until`, …) and rotation; that file belongs to the routing area.

## 3. DAG

```mermaid
flowchart TD
  REG["Registry / Profile (T13,T14)"] -->|"auth: Auth"| CRED["Credential (T19)"]
  VAULT[("vault secrets (C3)")] -->|"SecretName → sealed value"| CRED
  CRED -->|"mint / refresh / probe → ReachError"| LOGIN["LoginState (T29, C1)"]
  LOGIN -->|"token: TokenState"| LIST["Served (T33, C2)"]
  REG -->|"models map, WireFor"| INV
  LIST -->|"[]ServedModel"| INV["Inventory (T34)"]
  LOGIN -->|"Reach per login + RouteState rows"| INV
  STAGE["Stage: agent, provider, profile, model, uses"] -->|"RouteQuery"| CHECK{"Inventory.Check"}
  INV --> CHECK
  CHECK -->|"InventoryRow"| RES["route.Resolved (T37)"]
  CHECK -->|"Miss + nearest"| FAIL["decode error, nothing runs"]
  CAPREG["capability.Set (T45: C6 + C5)"] -->|"Set.For(uses, agent)"| CAPS["[]Capability (T38)"]
  STAGE -->|"uses []CapabilityID"| CAPS
  RES -->|"Model"| CFG["vendorcfg.Config (T46)"]
  CAPS -->|"FromCapabilities → mcp, skills"| CFG
  CFG -->|"Codec.Encode(base)"| FILES["vendor files / argv / rundir (T57) + Report"]
  RES -->|"RouteEnv"| ENV["EnvPlan (T58)"]
  CAPS -->|"CapEnv"| ENV
  PROXY["proxy: SignSessionToken"] -->|"cct_ token (T23)"| ENV
  RES -->|"profiles, pid"| PROXY
  ENV --> CHILD(["agent child process"])
  FILES --> CHILD
  CHILD -->|"request outcome → ReachError"| LOGIN
```

| Edge | From → to | Type on the edge | Function (existing → proposed) |
| --- | --- | --- | --- |
| E1 | Profile → Credential | `Auth`, `SecretName` | `providers.Resolve`/`CredSource` → `providers.CredentialOf(p, identity)` |
| E2 | Credential → LoginState | `ReachError` or success + `TokenState` | `Verdict`, `markLoginDead`, `recordTokenExpiry`, `router.MarkAuth`, `StoreVerdict`, `vault` probe mark → `providers.StoreReach` |
| E3 | LoginState → Served | bearer token (in memory only) → `Served` | `providers.LiveModels` + served cache write (unchanged) |
| E4 | Registry + Served + LoginState → Inventory | `[]InventoryRow` | `resolveAllProfiles` rows (`agent/modelroute.go`) → `router.Inventory(reg, now)` |
| E5 | Stage + Inventory → Resolved | `RouteQuery` → `InventoryRow` or `Miss` | `AcceptModel`, `judgeModel`, preflight auth finding → `Inventory.Check` |
| E6 | Stage + Set → Capabilities | `[]CapabilityID` → `[]Capability`, `[]Skip` | none → `Set.For` |
| E7 | Resolved + Capabilities → Config | `vendorcfg.Config` | per-driver `Render`/`Wire` bodies → `vendorcfg.FromRoute(r)` + `FromCapabilities(caps)` |
| E8 | Config → files | `map[string][]byte`, `Report` | `codexBlockFromArgv`, `renderCopilotMCP`, `renderGeminiMCP`, `WriteOpencodeOverlay`, `pi.WriteConfig` → `Codec.Encode` |
| E9 | Resolved → session token | `SessionClaims` | `agent.SessionToken`, `proxy.MintScopedToken` (unchanged) |
| E10 | Resolved + Capabilities + token → EnvPlan | `[]EnvVar` | `EnvSpec.Environ` + each driver's `Wire` env → `agent.ChildEnv` (expected set) |
| E11 | Child outcome → LoginState | `ReachError` | `markAuth` on fallback, proxy 401/403 handling, `Entry.Unserved`/`ModelDead`/`Cooling` writes → `providers.StoreReach` |

The graph is acyclic within one run; E11 feeds the next run.

### Worked example

Stage (placeholders throughout; `ws1` is an arbitrary profile name):

```json
{"id": "impl", "skill": "implement", "agent": "codex", "runner": "cli", "provider": "databricks",
 "profile": "ws1", "model": "databricks-gpt-5-2", "uses": ["mcp:web_search", "cli:gh"]}
```

| Step | Node | Value |
| --- | --- | --- |
| 1 | Profile | `databricks` → `ws1`: `preset: databricks`, `auth: {type: oauth, spClientId: "<id>"}`, `options.wire: serving` (vault overlay C4) |
| 2 | Credential | `{name: DATABRICKS_WS1_M2M, login: databricks·ws1, identity: sp, auth: m2m, source: vault, present: true, fp: "3b1f…"}` and `{name: DATABRICKS_WS1_OAUTH, identity: user, auth: oauth, …}` — values stay sealed |
| 3 | LoginState (C1, **written** on mint) `state/harness/access/login/databricks/ws1.json` | `{schema: 1, login: "databricks·ws1", serving: "sp", identities: {sp: {status: "ok", proof: "mint", checked_at: "2026-12-04T08:00:00Z", valid_until: "2026-12-04T08:15:00Z", fp: "3b1f…", token: {auth: "m2m", exp: "2026-12-04T09:00:00Z", minted_at: "2026-12-04T08:00:00Z"}}, user: {status: "needs_login", reason: "refresh_dead", proof: "mint", since: "2026-12-03T17:02:00Z", …}}}` |
| 4 | Served (C2, read; **written** only if older than 24 h) `state/harness/preflight/served-ws1.json` | `{schema: 2, profile: "ws1", fetched_at: "2026-12-04T06:10:00Z", models: [{id: "databricks-gpt-5-2", task: "llm/v1/chat", ready: "ready", api_types: ["responses"]}, …]}` |
| 5 | Inventory row | `{id: "codex@databricks·ws1/databricks-gpt-5-2", status: "ok", wire: "responses", endpoint: "proxy", exposure: "session_token"}` |
| 6 | Resolved | `{agent: codex, runner: cli, provider: databricks, profile: ws1, model: databricks-gpt-5-2, identity: sp, endpoint: proxy, wire: responses, exposure: session_token}` |
| 7 | Capabilities | `mcp:web_search` → `{kind: mcp, access: read, mcp: {transport: stdio, command: "<bin>/claude-code", args: [<web search argv>], approve: true}, secrets: [{env: "TAVILY_API_KEY"}]}`; `cli:gh` → `{kind: cli, access: write, cli: {command: "gh"}, secrets: [{env: "GH_TOKEN"}]}` |
| 8 | Config | `{model: {id: "databricks-gpt-5-2", provider_name: "claude-code", base_url: "http://127.0.0.1:18765/p/ws1/d/<dispatch>/responses", wire: "responses", key_env: "HARNESS_CODEX_API_KEY"}, mcp: {web_search: {transport: stdio, command: …, args: …, approve: true}}}` |
| 9 | Codec output (codex, headless) | delivery `argv`: `-c model_provider="claude-code"`, `-c model_providers.claude-code.base_url=…`, `-c model_providers.claude-code.env_key="HARNESS_CODEX_API_KEY"`, `-c model_providers.claude-code.wire_api="responses"`, `-c mcp_servers.web_search.command=…`, `-c mcp_servers.web_search.args=[…]`. `Report`: `[{vendor: codex, path: "mcp.web_search.env", kind: dropped, detail: "secret TAVILY_API_KEY is set in the child env, not in config"}]` |
| 10 | Session token | claims `{p: ["ws1"], pid: <child launcher pid>, s: "<start>", iat, exp, n: "9f2c41d07ab3e655", fz: ["ws1"], a: "codex", d: "<dispatch id>"}` |

**Files written by this run.** (a) `state/harness/access/login/databricks/ws1.json` (C1), only if the mint or a
request changed a status; (b) `state/harness/preflight/served-ws1.json` (C2), only on a listing refresh; (c) no
vendor file — a headless codex run takes its config as argv; an interactive render would write the managed block
of `~/.codex/config.toml` and `~/.codex/hooks.json`; (d) the orchestration area's own records
(`state/harness/dispatch/<id>.json`, `.log`, `.events.jsonl`), outside this catalog.

**Env NAMES the child receives** (names only):

| Source | Names |
| --- | --- |
| `base` | `PATH`, `HOME`, `USER`, `SHELL`, `LANG`, `LC_ALL`, `TERM`, `TMPDIR`, `PWD` |
| `route` | `HARNESS_CODEX_API_KEY` (secret: the `cct_` session token), `CLAUDE_CODE_CODEX_HDR_*` (header carriers, when the profile has headers) |
| `capability` `mcp:web_search` | `TAVILY_API_KEY` (secret) |
| `capability` `cli:gh` | `GH_TOKEN` (secret) |
| `harness` | the dispatch id and depth names (`proc.DispatchIDEnv`, `proc.DispatchDepthEnv`), `COWORKER_OVERLAY` (caps only, no route), the two rtk quiet names (`paths.RTKQuietEnv`, `paths.RTKTelemetryEnv`), the memory origin name (`memory.OriginEnv`) |

**Guaranteed absent:** `HARNESS_VAULT_KEY`, `CLAUDE_CODE_ROUTER_SECRET`, `DATABRICKS_*`, `OPENAI_API_KEY`,
`OPENAI_BASE_URL`, `ANTHROPIC_*`, `COPILOT_*`, `AGY_LLM_GATEWAY_*`, `CODEX_MODEL`, `CODEX_PROFILE`,
`CLAUDE_PROFILE`.

## 4. State machines

### 4.1 `Reach` of one identity (T30)

```mermaid
stateDiagram-v2
  [*] --> unverified: record absent
  unverified --> ok: mint / listing / live succeeded
  unverified --> needs_login: no credential, or refresh refused
  unverified --> rejected: 401 / 403 / invalid token
  unverified --> unreachable: transport / 5xx
  ok --> unverified: valid_until passed, or fp changed
  ok --> rejected: 401 / 403 on a request
  ok --> needs_login: refresh refused
  ok --> held: 429 / quota
  ok --> unreachable: transport / 5xx
  held --> unverified: held_until passed
  unreachable --> unverified: valid_until passed (30 s)
  needs_login --> unverified: fp changed (new login sealed), or valid_until passed
  rejected --> unverified: fp changed, or valid_until passed
```

| Transition | Who may make it |
| --- | --- |
| any → `ok` | the mint/refresh path (`providers.Credential`), a listing (`LiveModels`), the proxy on a 2xx upstream reply, `preflight --live` |
| any → `needs_login` | the mint/refresh path only (it is the only code that knows the refresh token is dead) |
| any → `rejected` | the proxy or a direct launch's driver on 401/403; a credential probe (`configure provider --check`) |
| any → `held` | the proxy on 429 (with `Retry-After`), a driver's quota classifier |
| any → `unreachable` | any caller that made the network call |
| any → `unverified` | nobody writes it: it is how an expired or foreign-`fp` record reads; `databricks login`, `vault set` and `vault rotate-secret` cause it by changing `fp` |

All writes go through `providers.StoreReach(LoginID, Identity, ReachError|ok)`; no other function touches C1.

### 4.2 `Reach` of one route (T31)

Starts absent (= inherits its login). `ok` ⇄ `unserved` by a fresh listing (writer: the listing refresh) or a
run-time endpoint-not-found (writer: proxy or driver); `ok` → `held` on a model-level 429/quota (writer: proxy or
driver), back when `held_until` passes; `→ rejected` on a model-level 403 (writer: proxy). A row is deleted when
its login's `fp` changes.

### 4.3 `TokenPhase` (T22, derived)

`fresh` → `stale` (stale window before `exp`, at most 20 min) → `expired` (last minute, or past `exp`) → `fresh`
after a refresh. Only the credential cache makes the refresh; the keepalive starts one under 15 minutes remaining.
Nobody stores the phase.

### 4.4 Credential lifecycle (T19)

`absent` → `present` (`vault set`, `databricks login`, `configure`; owner only) → `present` with a new `fp`
(`vault rotate-secret`, a re-login, an `oauth` refresh that re-seals) → `absent` (`vault rm`; owner only). The
harness itself writes only the `oauth` refresh re-seal and the `_M2M_ACCESS` cache.

### 4.5 Session token (T23)

`minted` (launcher, through the proxy with the router secret) → `valid` while the bound process lives, `now` is
inside `iat`–`exp`, and the called profile is in `p` and inside the fence → `refused` (process gone, outside the
window, or out of scope; decided by the proxy on each request, nothing is stored). No revocation list exists; the
process binding is the revocation.

### 4.6 Served listing (T33, derived)

`cold` (no file) → `fresh` (written by a listing refresh) → `stale` (24 h) → `fresh`. Routing never refreshes over
the network; preflight and `models preflight --live` do.

## 5. Human-authored documents

| Document | Where | Format | Why this format |
| --- | --- | --- | --- |
| Provider overlay | vault `overlay/providers`, edited through `claude-code configure provider`, `vault set` | JSON | It is written by a tool far more often than by hand, replaced by name, validated by `Registry.validate`, and holds argv arrays and nested maps that YAML's implicit typing would make ambiguous (`no`, `on`, bare numbers). It sits in the vault because it names account ids and commands |
| Capability overlay | vault `overlay/capabilities`, edited through `claude-code vault set capabilities` | JSON | Same store, same replace-by-id rule, same loader shape as providers: one mechanism to learn |
| Agent definition | `agents/<name>.md` | Markdown + YAML frontmatter | The body is a prompt a person writes and reviews as prose; the frontmatter is a short flat record. Every vendor that has sub-agents reads this shape or a projection of it |
| Skill | `skills/<name>/SKILL.md` | Markdown + YAML frontmatter | Same reason; it is also the format the vendors publish |
| Pipeline / orders | a `.json` file given to `agents dispatch` | JSON | Orchestration area; strict decode (`DisallowUnknownFields`) |

**Provider overlay row** (keys of T14/T15; all optional unless marked):

| Key | Type | Notes |
| --- | --- | --- |
| `provider` | `ProviderID` | Req |
| `protocol` | `Wire` | Req unless `preset` derives it |
| `base_url` | `string` (https; http on loopback) | Req unless `routes` or `preset` |
| `routes` | `map[Wire]string` | relative path or absolute URL |
| `auth.type` | `AuthType` | Req |
| `auth.header` | `HeaderStyle` | |
| `auth.env` | `EnvName` | |
| `auth.file`, `auth.command`, `auth.refreshCommand` | `string` | |
| `auth.ttl` | `int` seconds | |
| `auth.agent` | `AgentID` | only with `type: cli` (today `auth.login`) |
| `auth.clientId`, `auth.spClientId`, `auth.accountId`, `auth.workspaceId` | `string` | non-secret ids |
| `account` | `string` | provider account name (today `login`) |
| `preset` | `"databricks"` | derives protocol, routes, auth commands, env |
| `host` | `string` (https origin) | with `preset` |
| `cliProfile` | `string` | `~/.databrickscfg` profile |
| `models` | `map[alias]ModelID` | aliases `opus`, `sonnet`, `haiku`, `fable` |
| `headers` | `map[string]string` | a secret-looking value is redacted on print |
| `env` | `map[EnvName]string` | |
| `options` | `{wire: Surface, warehouse_id, prices, google_tools, last_resort, disabled}` | |
| `concurrency` | `int` | |
| (whole row) `null` | | removes a built-in row |

**Capability overlay entry** (keys of T38–T44): `kind` (Req), `title`, `agents []AgentID`, `access` (Req), `env
[]EnvName`, `secrets [{env, name}]`, and one of `cli {command, args, check}`, `mcp {transport, command, args, url,
headers, tools [{name, access, idempotent}], approve}`, `skill {path}`, `api {base_url, auth_header, docs}`,
`plugin {agent, ref, version}`, `source {sync, done}`; `null` removes a built-in.

**Agent definition frontmatter** (`agents/<name>.md`):

| Key | Type | Notes |
| --- | --- | --- |
| `name` | `string` | Req; equals the file stem |
| `description` | `string` | Req |
| `model` | alias, `ModelID` or `inherit` | |
| `agent` | `AgentID` | which CLI runs it |
| `profile` | `ProfileID` | |
| `effort` | `string` | |
| `tools` | `[]string` | vendor tool names |
| `uses` | `[]CapabilityID` | **new, optional**: capabilities the role needs; rendered per vendor |
| `maxTurns` | `int` | claude only |

**Skill frontmatter** (`skills/<name>/SKILL.md`): `name string` (Req), `description string` (Req),
`allowed-tools string` (vendor tool names, comma-separated), `metadata.scope string`, `metadata.paths []string`,
`metadata.uses []CapabilityID` (**new, optional**: e.g. `web-explorer` → `mcp:web_search`, so a stage that loads
the skill gets the server without naming it twice).

**Markdown or YAML considered, and why not more.**

- YAML for the two overlays: rejected. They are tool-written, nested three levels, and carry argv arrays; JSON has
  one spelling per value and an existing strict decoder and schema path (`I/assets/agentconfig/overlay.schema.json`
  pattern).
- Markdown + frontmatter for capabilities (one file per capability, like a skill): considered because a capability
  could carry usage notes for the agent. Rejected for the registry — a `skill` capability already is that
  document; the other kinds are five to ten typed fields with no prose. A capability that needs prose points at a
  skill.
- YAML as a standalone carrier: used nowhere new. It appears only as frontmatter, where the vendors require it.
- TOML: only where codex requires it (`config.toml`, `agents/<name>.toml`).

## 6. Old → new mapping

**Status spellings.**

| Old (where) | New |
| --- | --- |
| `AuthVerdict` `ok` | `Reach` `ok`, proof `mint` |
| `AuthVerdict` `needs_login` | `needs_login` (+ `no_credential` or `refresh_dead`) |
| `AuthVerdict` `rejected` | `rejected` (+ `http_401` / `http_403` / `invalid_token`) |
| `AuthVerdict` `transient` | `unreachable` (+ `transport` / `http_5xx`), or `held` + `http_429` |
| Probe `login` (`authorize.go:238`) | not a status: `auth.type` is `cli`; the identity's status comes from a `local` proof |
| Probe `verified` | `ok`, proof `listing` |
| Probe `rejected` | `rejected` |
| Probe `unreachable` | `unreachable` + `transport` |
| Probe `unverified` | `unverified` + `never_checked` |
| Router `Verdict.Status` `ok` (source `listing`/`live`) | `ok`, proof `listing` / `live` |
| Router `Verdict.Status` `auth` | `rejected` |
| Router `Verdict.Status` `unknown` | `unreachable` or `unverified` by cause |
| `GateAuth` `"auth"`, preflight `Finding.Check` `"auth"` | `Miss.kind` `login_dead` |
| `CredSource` `vault`, `env`, `command`, `cli`, `none` | same values |
| `CredSource` `auth.file` | `file` |
| `CredSource` `missing` | `source: none` + `present: false` → status `needs_login` + `no_credential` |
| `UnacceptedKind` `prefixed` | `MissKind` `prefixed` |
| `UnacceptedKind` `unserved` | `MissKind` `model_unserved` (`Reach` `unserved`) |
| `UnacceptedKind` `cold` | no miss; Inventory row with `unverified` |
| `UnacceptedKind` `unknown` | `MissKind` `model_unknown` |
| `ModelRoute.Served` `no` | route `Reach` `unserved` + `not_listed` |
| `ModelRoute.Served` `unverified` | route `Reach` `unverified` |
| `LoginState.State` `"needs_login"` / `"rejected"` (string) | `Reach` (typed) |
| vault `verify_status` `verified` / `rejected` | `ok` (proof `listing`) / `rejected` on the identity |
| `ServedModel.Ready` `"READY"` / `""` / other | `Ready` `ready` / `unknown` / `not_ready` |
| `IsReady()` | `Ready.Usable()` |
| `ReadyChat()` | `Ready.Proven()` and `task == "llm/v1/chat"` |
| quota state `exhausted` (`router/state.go:50`) | `held` + `quota` on the login (the quota numbers stay in the routing area) |
| `cacheState` miss / fresh / stale | `TokenPhase` `expired` / `fresh` / `stale` |
| `retry.Error.AuthReason` (free text) | `ReachError.Reason` |

**Auth and identity spellings.**

| Old | New |
| --- | --- |
| `oauth` (auth type) | `oauth` |
| `u2m` (expiry `method`, CLI text `ValidU2M`) | `AuthType` `oauth` + `Identity` `user`; display may still print `u2m` |
| `databricks-cli` | vendor value in `~/.databrickscfg` and the OAuth client id; never one of ours |
| `user` (overlay `identity`, `--user`) | `Identity` `user` |
| `sp` (`IdentitySP`, file suffix `.sp`, label `identity sp`) | `Identity` `sp` |
| `Provider.Login` / JSON `login` (GitHub user) | `Profile.account` |
| `Auth.Login` / JSON `auth.login` (agent name) | `Auth.agent` (`AgentID`) |
| `Provider.Account()` / `router.AccountOf` / `ProviderAccount` (`provider·profile`) | `LoginID` |
| `ModelRoute.Account`, `ModelRoute.Login` | `InventoryRow.id`'s `LoginID`; `Profile.account` |
| "login" as a noun for the stored sign-in | `LoginState` — the only remaining meaning |
| "passthrough" (`ErrPassthrough`, claude `passthrough` flag) | `Exposure` `own_login` |
| "direct" / "proxied" booleans (`o.Direct`, `ep.Routed`) | `EndpointKind` + `Exposure` |

**Stores.**

| Old store | Key today | Lifetime today | New home |
| --- | --- | --- | --- |
| `state/harness/cache/login-state/<profile>.json` (`loginRecord`) | profile | until cleared; retry window 10 min | C1 `identities.user.{status, since, valid_until}` |
| `quota.json` `auth_reason` + `auth_at` | account key `provider·profile` | 6 h | C1 `identities.<serving>.{status: rejected, reason}` |
| `quota.json` `verified` map | `profile\|account\|model\|effort`, bound to `cred_fp` | 15 min ok / 30 s other | C1 identity (empty model) or `routes[RouteID]` |
| vault record `verify_status` + `verified_at` | secret name | 6 h | C1 identity, proof `listing` |
| `state/harness/cache/token-expiry/<profile>[.sp].json` | profile, `.sp` suffix | until rewritten | C1 `identities.<id>.token` |
| `quota.json` `unserved`, `model_dead`, `cooling` | wire model / canonical model / `·` | hold times | C1 `routes[RouteID]` (`unserved` / `held`), login-level `held` |
| in-process `loginMarks`, `loginNoted` (`loginstate.go:83-86`) | profile | process life | stay in-process as the write-failure fallback of `StoreReach` |

**Types.**

| Old | New |
| --- | --- |
| `providers.LoginState`, `loginRecord` | `LoginState` (T29) |
| `tokenExpiryRecord` | `TokenState` (T22) |
| `providers.AuthState`, `ProviderStatus`, `vault.SecretMeta` | `Credential` (T19) + `IdentityState` |
| `router.Verdict` | `IdentityState` / `RouteState` |
| `AuthVerdict`, `loginRequiredError`, `catalogStatusError` | `ReachError` (T32) |
| `agent.UnacceptedError` | `Miss` (T36) |
| `agent.ModelRoute` (as an availability row) | `InventoryRow` (T35) |
| `agent.Signin.Check` result `(AuthVerdict, string)` | `(Reach, Reason, detail)` |
| `agent.Endpoint{Base, Key, Routed}`, `WireRoute{…, Cred, Routed}` | `route.Resolved` + `EnvPlan`; the credential never travels in a struct field named `Cred` past the launcher |
| per-driver MCP entry builders | `Capability` + `Codec.Encode` |
| `EnvSpec` deny lists | unchanged; `EnvPlan` is the expected set beside them |

## 7. Open decisions for the owner

Each closure of a leak would be a new restriction (R40); none is assumed.

- [ ] **D1 — Lifetime of a condemning status (`needs_login`, `rejected`).**
  Today: four values — 10 min retry window (`loginSuppress`), 6 h (`authMarkTTL`), 6 h (vault `probeTTL`), 30 s
  (`verdictOtherTTL`). All are cleared at once by a credential change.
  (a) 10 min: at most 6 failed re-checks per hour per dead login; the router retries a rejected key 36× more often
  than today's 6 h mark. (b) 6 h: a dead `oauth` login is retried 36× less often than today — a longer hold,
  which is a new wait. (c) 30 s: up to 120 re-checks per hour.
  Recommended: (a). It is the shortest value that already governs the most fragile path (the single-use refresh),
  and it loosens the other two. Blocks: C1 schema. Answer: —
- [ ] **D2 — Claude children hold the vault master key and can read any profile's credential.**
  Today: `injectVaultKey` sets `HARNESS_VAULT_KEY` in every Claude launch; `claude-code resolve --secret --profile
  <any>` returns that profile's credential with no check; any tool subprocess under Claude can run it. The key is
  there for hooks: `secrets-out` already asks the proxy's mask socket first (`redact.ProxyMask`,
  `hooks/secrets/secretsout.go:68`; `state/harness/run/mask.sock`) and opens the vault only when that fails
  (`:81`); which other hooks open the vault is not counted yet.
  (a) Report only: a line in the existing `state/harness/audit.jsonl` (names only) whenever `resolve --secret
  --profile` names a profile outside the launch's token scope, and a doctor row counting them. No behaviour change. (b) Scope check: refuse a profile
  outside the launch's scope — **a new restriction**; it also breaks any script that relies on it (count unknown
  until (a) has run). (c) Remove the key from the child env and let hooks reach the vault through the keyring or
  the proxy — **a new restriction** for hooks on machines with no keyring; adds a keyring read per hook (cost
  unmeasured; R22 needs a before/after).
  Recommended: (a) now; decide (b)/(c) on the counts it produces. Blocks: nothing. Answer: no restriction (owner, 2026-12-04: do not add any blocking gate or scope refusal).
- [ ] **D3 — Direct routes put the upstream credential where the child can read it.**
  Today: codex and opencode get it in `HARNESS_CODEX_API_KEY` / `HARNESS_OPENCODE_API_KEY`, copilot in its
  provider token variable, claude through the helper command; gemini and pi cannot run direct.
  (a) Label only: `Exposure: real_credential` on the resolved route, shown in `--dry-run`, `gateway resolve` and
  the `ran on` line. (b) Additionally use a command instead of a value where the vendor has one
  (`COPILOT_PROVIDER_API_KEY_COMMAND` exists as a name in `envscrub.go:32`; codex and opencode have no verified
  equivalent). (c) Proxy-only for agents with no command form — **a new restriction** (removes `endpoint: direct`
  for 2 agents).
  Recommended: (a) + (b) for copilot. Blocks: T25, T37. Answer: —
- [ ] **D4 — A stage that names a dead login: fail at decode, or at run-time preflight as today?**
  Today: an unserved model fails early with nearest ids (R8); an auth-marked profile fails at preflight
  (`agent/preflight.go:246`), after the pipeline started.
  (a) Decode: the same refusal, earlier; `--dry-run` shows it. It is the same outcome moved, but a 10-minute-old
  mark could stop a pipeline whose login was fixed without a credential change. (b) Keep at preflight; decode
  prints a note.
  Recommended: (b) with the note, since (a) widens when a refusal fires. Blocks: `Inventory.Check` step 3.
  Answer: —
- [ ] **D5 — Renaming the two `login` keys (`login` → `account`, `auth.login` → `auth.agent`).**
  Today: both are JSON keys in `defaults.json` (3 built-in rows use `auth.login`) and in stored vault overlays.
  (a) Rename Go fields and JSON keys; decode accepts the old key for one vault schema step (8 → 9 migration
  rewrites stored rows). (b) Rename Go fields only; JSON keys stay. (c) Leave both.
  Recommended: (a); the migration is one function and removes the double meaning from every file a person reads.
  Blocks: C3, C4, C7. Answer: —
- [ ] **D6 — Home of the reach records.**
  (a) New `state/harness/access/login/<provider>/<profile>.json` (C1), one atomic file per login, plus the
  optional JSONL history (C13). (b) Keep the fields in `quota.json` under one typed sub-object.
  Recommended: (a) without C13 at first. `quota.json` is rewritten under one lock by every pick; health writes
  from the proxy would contend with it (today `StoreVerdict` already gives up when the lock is busy,
  `router/state.go:107-117`). Blocks: C1. Answer: —
- [ ] **D7 — Where a capability's secret is delivered.**
  Today: leaves get secrets through vault `@secret` env, i.e. in the agent's own environment.
  (a) Agent child env, by declared name (today's mechanism, now computed). The agent's shell tool can read it.
  (b) Only in the capability's own process env via the vendor's MCP `env` block — the value would be written into
  a vendor config file; rejected on that ground. (c) A launcher trampoline that resolves the secret when the
  server starts — needs vault access in the child (D2) or a proxy endpoint that hands out capability secrets for a
  session token; larger change.
  Recommended: (a); revisit (c) together with D2. Blocks: `CapEnv`. Answer: —
- [ ] **D8 — Session-token claims `a` (agent) and `d` (dispatch id).**
  Today: the agent is a request header the child sets itself (`proxy.AgentHeader`); the dispatch id is in the URL
  path. (a) Add both as signed claims, used for attribution and usage rows only. (b) Also enforce them (an
  agent-specific refusal at the proxy) — **a new restriction**. (c) Leave the claims as they are.
  Recommended: (a). Token size grows by about 40 bytes of 4096. Blocks: T23. Answer: —
- [ ] **D9 — Servers and tools present in a vendor file that no capability declares; and `readOnly` stages using
  `write` capabilities.**
  (a) Keep them, list them in `Report` (`extra`) and in `--dry-run`. (b) Strip undeclared entries from per-run
  config — **a new restriction**.
  Recommended: (a). Blocks: `Codec.Encode`. Answer: —
- [ ] **D10 — Dependencies.**
  `BurntSushi/toml` indirect → direct (already in `go.sum`; 0 new modules). JSONC: a stdlib comment stripper in
  `vendorcfg` (about 60 lines) vs a library (1 new module). MCP: `modelcontextprotocol/go-sdk` is not needed to
  write config; adopting it for the built-in web-search server is a separate change (1 new module tree).
  Recommended: toml direct, stdlib JSONC, no MCP SDK in this work. Blocks: `vendorcfg/format.go`. Answer: —
- [ ] **D11 — Capability overlay carrier.**
  (a) JSON in the vault beside `providers` (C5). (b) One Markdown + frontmatter file per capability under a
  tracked `capabilities/` directory (reviewable in git, but secrets' names and private URLs would be committed to a
  public repo).
  Recommended: (a). Blocks: C5. Answer: —
- [ ] **D12 — The vault stays bbolt although the convention says sqlite for queried stores.**
  Today: `state/vault.db` is bbolt, schema 8, six buckets; every read is a lookup by bucket and name.
  (a) Keep bbolt; record it as the one stated exception. (b) Move to sqlite: one store technology, at the price
  of migrating sealed secrets (a failed migration loses every login).
  Recommended: (a); nothing queries the vault relationally. Blocks: C3. Answer: —

## Differences from the earlier proposal (parent plan, Interface 3 and 4)

| Earlier | Here | Why |
| --- | --- | --- |
| `Capability.ID string`, `Kind` = cli, mcp, skill, api, source | `CapabilityID` `<kind>:<name>`; adds `plugin` | the brief lists plugin; a kind prefix lets `Stage.Uses` be validated without loading the registry |
| flat `Command`, `Args`, `URL`, `Scripts map[string]string` | one typed block per kind (T40) | `Scripts["sync"]` is a stringly-typed union; `source {sync, done}` is checked at decode |
| `ReadOnly bool` | `Access` enum + `ToolSpec` | one server can hold read and destructive tools |
| `Secrets []string` | `[]SecretRef{env, name}` | the consumer's variable name and the vault name differ today (`@secret:<NAME>`) |
| `Codec` with `Decode` and `Encode` | `Codec` + optional `Decoder` / `Encoder` | pi cannot decode; claude `settings.json` cannot be encoded (hard rule 1) |
| `FileSpec` unspecified | adds `owner` and `delivery` | three vendors take config as argv, env or a private run dir, not as a home-directory file |
| `Report` "lists what the target cannot hold" | `Loss` with `LossKind` | callers need to tell `dropped` from `not_written` |
| availability = "a closed list computed from valid credentials" | `Inventory` with `Reach` per row, `unverified` rows kept | today a cold listing is a note, not a refusal; dropping those rows would refuse runs that work now |

## Differences from the Argon draft

The job `20261204T074939.058-gemini` finished (9m55s, `databricks-gemini-4-argon`) and returned a full draft. Its
claims were checked against the code at `c2aa14027`.

**Folded in from it** (each verified first):

| Item | Where it landed |
| --- | --- |
| The `…_M2M_ACCESS` payload has its own shape (`access`, `bind`) | T21b `SealedAccess` (`authtype.go:659-662`) |
| A capability should say which runners can carry it | T38 `runners` |
| A route row should say what it costs | T35 `billing`, with the existing values `subscription`, `credits`, `free` (the draft's `sub`, `metered` do not exist) |
| MCP server timeout | T48 `timeout` |
| Copilot hooks live in `~/.copilot/hooks/claude-code-harness.json`; copilot and opencode get projected agent files; opencode's second file is `tui.json` / `cli.json` | T57, corrected rows |
| An audit log exists and `secrets-out` already asks the proxy before the vault | D2 (facts), C13 (uses `state/harness/audit.jsonl`) |
| bbolt versus sqlite for the vault is an owner decision | D12 |
| The fingerprint should not need an unseal | T12 now states what it is today: a hash of vault set-times |

**Disagreements.**

| Argon draft | This file | Reasoning |
| --- | --- | --- |
| Both leak paths are closed in the design: the vault key leaves every child, `resolve --secret` returns only session tokens inside a child, `--direct` always goes through the proxy | D2 and D3 are owner decisions; today's behaviour stands until answered | Each closure removes something that works now (hooks reading the vault, `endpoint: direct`), which R40 denies unless the owner asks. The draft lists two of them as decisions but writes the types as if already decided (`Transport` has no direct value) |
| `SessionTokenClaims` v2: new claim names (`v`, `jti`, `ag`, `rn`, `ac`, `cl`, `cap`), RFC3339 times, expiry 90 minutes after issue, `AllowedCells` and `Capabilities` enforced by the proxy | Existing claims kept; `a` and `d` added for attribution only (D8) | Renaming claims invalidates every live token at upgrade. A 90-minute expiry replaces a 365-day one whose real limit is the bound process (`sessiontoken.go:22-23`): a new time limit. Per-cell and per-capability enforcement are new refusals. An editor passthrough header is never renewed, so a short expiry breaks it |
| One status with `ready`, `exhausted`, `cooling`, `unaccepted`; no value for "present but unproven" | `ok`, `held` (+ reason `quota` / `http_429`), `unreachable`, `unverified`; agent/model mismatch is a `Miss`, not a status | The draft derives `ready` from "a token exists and has not expired". That is presence, not reachability: a revoked key reads `ready` until a request fails. Today's code keeps the two apart (`ProbeUnverified`, `ServedUnverified`, cold listing = note). `ok` is kept because it is the value already persisted |
| `AuthMethod` adds `command`, drops `pat`; cites `AuthCommand` at `providers.go:41-48` | `AuthType` unchanged: `oauth`, `m2m`, `pat`, `key`, `cli`, `none` | No `AuthCommand` exists; `command` is a source of a `key` (`auth.command`), and `pat` is a sealed type in `authTable` (`authtype.go:970-976`). Changing persisted values needs a migration for no gain |
| `AuthSource` drops `env` and `missing` because "secrets live only in vault or `auth.command`" | `CredSource` keeps `env`; only `missing` folds into `present: false` | The code reads the process env first (`Credential`, `creds.go:49`; `rules/credentials-proxy.md` → Source order). Dropping `env` would stop keys that resolve today |
| `Protocol` renamed to `openai-chat`, `openai-responses`, `google-genai`, plus `copilot-sdk`, `opencode-hub` | `Wire` keeps `anthropic`, `openai`, `responses`, `gemini`, `invocations` | These are persisted registry keys (`protocol`, `routes`) and validated as such (`providers.go:376`). The two added values are transports of an agent, not wire dialects of a provider |
| `ProviderID` is an open pattern with about 28 examples (`azure`, `bedrock`, `xai`, …) | closed set from the registry: six values | The owner's requirement is "not unlimited options"; `route.Providers` lists six (`route/route.go:16`) |
| `IdentityKind` adds `default` | `Identity` stays `user`, `sp`; `LoginState.serving` says which one a default request uses | `default` hides which credential served; the record should name it |
| Secret names `DATABRICKS_DEV_SECRET`, `…_SECRET_ACCESS`; profile `databricks-dev` in examples | `…_M2M`, `…_M2M_ACCESS` (`authtype.go:52-64`, `:668`); placeholder profile `ws1` | The draft's names do not match `SecretName`; examples must not suggest a profile name the code knows |
| `SessionTokenID` `stk_<run>_<nonce>` | `TokenID` = the existing 16-hex nonce | A second prefixed id for the same token adds a format without a reader |
| `RouteCellID` `<agent>/<provider>·<profile>/<model>` | `RouteID` `<agent>@<provider>·<profile>/<model>` | Model ids contain `/` (`github-copilot/…`); with `/` on both sides the agent and the model cannot be split without knowing the agent list. One `@`, then the first `/`, is unambiguous |
| One file `state/access.json` for all accounts and cells, also replacing `quota.json` and the served cache | One file per login (C1); served cache and quota stay where they are | A single file is rewritten by every process that learns anything, under one lock; `StoreVerdict` already drops writes when that lock is busy. The served listing has a different writer and a 24 h life; quota belongs to the routing area |
| `CredentialRecord` replaces `vault.Record`, adding `Account`, `Method`, `Format`, `ExpiresAt` to the stored row | `vault.Record` unchanged; expiry lives in `LoginState.identities.<id>.token` | A key from `auth.env`, `auth.file` or `auth.command` has no vault row to carry expiry; one place for all auth types is the login record |
| `VendorCodec` has `Encode` only; `RenderedFile{Path, Format, SliceKey, Content}` | `Codec` + optional `Decoder`/`Encoder`, `FileSpec` with `owner` and `delivery`, `Report` | The owner's first example is a conversion ("settings.json to codex toml"), which needs decode. The draft has no way to say what was lost, and treats headless codex as a file write when it is argv |
| `VendorConfig` lives in `internal/routing/agentconfig` and embeds `*ResolvedRoute` | `vendorcfg.Config` in `internal/platform/vendorcfg`, no route inside; `FromRoute(r)` builds the `Model` part | The parent plan's rule is "mostly io file processing, won't import much"; a config type that imports the route package cannot be used for a plain file conversion |
| `Capability.RequiredSecrets` are injected by the proxy, never placed in the child env; a `proxy_http` transport `/cap/<name>` | secrets go to the child env by declared name (today's `@secret` path); the proxy route is option (c) of D7 | A stdio MCP server or `gh` does not call through the proxy, so the proxy cannot inject their secret; the draft's rule would leave them without one. The proxy-brokered form is a new component, listed as a decision |
| `ChildEnvPlan.Wiped` includes "any variable whose value looks like a secret"; `Base` includes `SSH_AUTH_SOCK`, `XDG_*` | `EnvPlan` is the expected set; today's name-based scrub stays | Scrubbing by value shape is a new drop rule (R40) and would remove values a user set on purpose with `--keep-env` |
| Every vendor file and every agent/skill frontmatter gets a `schema` key | `schema` only on files the harness owns | Vendor CLIs own their files' keys; an unknown top-level key can fail a strict vendor parser. Frontmatter `schema: 1` on agent and skill files would be projected into five vendors' formats |
| Rule documents (`rules/<name>.md`) listed as an access document | not listed | They belong to the guidance area (A1/A2 neighbours); nothing in access reads them |
| Wrong references | — | `claude-code-hooks` binary (it is `bin/.hookd`), `proc.ScrubSecrets`, `HARNESS_PROXY_SECRET`, `HARNESS_RUN_ID`, `project.AgentMeta`/`SkillMeta` in `frontmatter.go`, `OPENAI_BASE_URL` as codex's route variable, `AGY_LLM_GATEWAY_BASE_URL` (it is `AGY_LLM_GATEWAY_URL`), `HARNESS_OPENCODE_BASE_URL`: none of these exist at the snapshot |

## Phases

This file is a schema catalog. It adds no implementation phase of its own: adoption runs through the parent
plan's phases (1.2 Inventory, 3.1 Capability registry, 2.x codecs, 5 computed env), which cite the type numbers
above. Static gate for any commit that implements a type from this catalog:

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/routing/... ./internal/platform/... ./internal/agent/...
```

### Phase 0 — Baseline (no commit)

No runnable surface changes in this document. When a parent-plan phase adopts a type, its Phase 0 captures
`claude-code gateway resolve <agent> --all-profiles --format json` for each agent and
`claude-code vault ls providers` (names and states only) to diff the Inventory against.

## Tasks

- [ ] Phase 0.1 Owner answers D1–D12 in section 7 — leaf: main — Agent: owner — Blocked by: none — owns:
  `plans/claude-code/2026-12-04-schema-access.md`
- [ ] Phase 0.2 Fold accepted answers into the parent plan's Interface 1, 3 and 4 and its Phase 1.2, 3.1, 5 —
  leaf: main — Agent: claude (opus) — Blocked by: Phase 0.1 — owns:
  `2026-12-04-inventory-as-found.md`

## Risks

| Risk | Catcher |
| --- | --- |
| A status TTL shorter than today's 6 h mark makes a rejected key retry more often | D1 states the count; the proxy's request log shows repeated 401s per login per hour |
| Folding `quota.json` health fields while the routing area redesigns the same file | section 2 names exactly which fields move; the routing catalog must list the same six |
| `Inventory` built from a stale listing hides a model that is served now | rows from a non-fresh listing carry `unverified`, never absent; negative control: with the served file deleted, the route still resolves with a note |
| Codec `Encode` re-marshals instead of splicing and reorders a user's file | same-vendor round trip on the Phase 0 reference files must be byte-identical (parent plan 2.2–2.4) |
| A capability secret named like a route secret reaches a child | existing `RouteSecretGuard` path is reused; control: a capability declaring `DATABRICKS_WS1_M2M` yields a `Skip`, and the name is absent from the `EnvPlan` |

## 8. Missing details and cross-catalog alignment (audit 2026-12-04)

- **Agent-independent model health on `LoginState` (T29):** `LoginState.routes` keys by `RouteID`, which embeds
  `AgentID`. A model-level 429, quota denial or unserved endpoint applies to every agent on that login. Add
  `models map[ModelID]RouteState` on `LoginState` for agent-independent model state, keeping `routes[RouteID]` for
  agent-specific facts (`tools` probe, dialect). Matches `2026-12-04-schema-proxy-router.md` D3.
- **Five `Runner` values (T2, T38):** T2 lists only `cli` and `pi`; align with orchestration's `route.Runner`
  (`cli`, `pi`, `serve`, `sdk`, `http`). Update `Capability.runners` defaults: `serve` (opencode server) carries
  `cli`, `mcp`, `skill`, `plugin`, `api`, `source`; `sdk` (Copilot SDK) carries `cli`, `mcp`, `skill`, `api`,
  `source`; `http` carries none (tool-less).
- **Vendor config omissions in T57:**
  - Claude launch settings must write `plansDirectory` from the single `PLANS_DIR` / `PLAN_DRAFTS_DIR` resolver
    (`2026-12-04-rulings.md`), never a hardcoded path.
  - TypeScript extensions under `mods/` (`agents-band`, `agents-chat`, `codemode`, `dispatch-spawn`, `slash-usage`)
    register via `Capability{kind: plugin}` and render into Claude/Pi/opencode plugin paths.
  - OpenCode v2 `cli.json` (beside `opencode.json`) and its plugin registration list must be included in the opencode
    codec's `FileSpec` rows.
- **Greenfield vault bootstrap (`store/vault`):** starting from an empty directory requires a defined first-run sequence:
  (1) generate a 32-byte root key and store in OS keyring (macOS Keychain / Linux secret-service) with `HARNESS_VAULT_KEY`
  and key-command fallback; (2) initialize bbolt schema v1 with buckets `env`, `overlay`, `secrets`, `cache`,
  `settings_backups`, `meta` (`vault_id`, `kid`); (3) support key rotation (`kid`) and `settings_backups` retention cap;
  (4) optional one-shot import command from `/Users/edotau/.claude/state/vault.db` (never automatic per rulings). Full
  storage spec lives in [2026-12-04-schema-platform-foundations.md](2026-12-04-schema-platform-foundations.md).
