---
scope: harness
when: working on credentials, vault secrets, loopback proxy, or Databricks auth
paths:
  - "internal/routing/databricks/**"
  - "internal/platform/vault/**"
  - "internal/proxy/**"
  - "internal/dev/databricks/**"
---
# Credentials, Proxy, Databricks

Core invariants for credentials, proxy routing and Databricks auth. Deep mechanics (env overrides, gemini routes,
advisor bridge, Jev, proxy teams, catalog sync, read-only API, cost/spend cap/weights, Gemini built-in tools, session
tokens): `docs/reference/proxy-and-databricks.md`. Task-first Databricks how-to: `skills/dbx-expert/SKILL.md`.
Provider schema and model selection: `providers.md`.

## Credentials

| Topic | Rule |
| --- | --- |
| Source order | First non-empty wins, name by name: canonical name (`ANTHROPIC_KEY`) in process env then vault (AES-256-GCM) → `auth.env` (`ANTHROPIC_API_KEY`) in process env then vault → `auth.file` → `auth.command` (cached `auth.ttl` s, default 300, re-run on 401). Sealed `oauth`/`m2m`/`pat` live in vault only; `cli` profiles use the CLI login |
| Helper & redaction | `claude-code resolve --secret --profile <p>` is Claude Code's `apiKeyHelper`; no key lands in `settings.json`. Credential verbs redact unless `--secret` (main only, R14). Leaves receive secrets via vault `@secret` or overlay `set` `@secret:<NAME>` |
| Vault key | 32 random bytes from `HARNESS_VAULT_KEY` → OS keyring (`claude-code`) → `key_command` (JSON argv, no shell); no key file written. `vault.AdoptEnvKey` strips `HARNESS_VAULT_KEY` from child env except the launched Claude session; `vault rotate-secret` re-seals keeping old keys |
| Databricks & transcripts | `oauth` seals refresh+access together, `pat` is sealed, `m2m` mints from sealed SP secret (`databricks token --copy` clears after 30 s; a clipboard manager or killed clear process can retain it). `doctor secrets` only scans (7 d default, `--days 0` all); `--fix` masks idle Claude and harness transcripts in place (Codex and Copilot stores are not covered); `doctor scan\|git` audit leaks |

```bash
claude-code vault set [secrets KEY]               # bare on a terminal = guided dialog
claude-code vault import keys.env                 # then delete the plaintext file
claude-code doctor scan|git|secrets               # leak audits; never print values
```

- **No Anthropic account for external agents** (owner, 2026-11-30): codex, copilot, gemini, opencode and pi never use
  `anthropic` rows, `ANTHROPIC_API_KEY`/`ANTHROPIC_KEY` or a claude.ai login (`agent.Serves`, `ask.canUse`,
  `proc.ScrubAgentCredentials`).
- **Environment overrides:** 16 process/vault env vars (`HARNESS_KEEP_ENV`, `HARNESS_HEADERS`, `COWORKER_OVERLAY`, …):
  `docs/reference/proxy-and-databricks.md` → Environment overrides.

## Databricks routes (key rule)

| Agent | Route |
| --- | --- |
| all | Workspace serving endpoints only (`options.wire` ≠ `serving` refused; never Unity AI Gateway): claude `/serving-endpoints/anthropic`, codex `/responses`; copilot and opencode pick per model (Claude `/anthropic`, Responses-only GPTs `/responses`, else `/chat/completions`) |

gemini on Databricks, without `--profile` and on Google: `docs/reference/proxy-and-databricks.md` → Gemini routes.

## Databricks service-principal identity

**Remote and switching machines:**

- `--remote <host>` signs in and seals here (`--host` forwards the callback); `claude-code --host <h> <verb …>` runs
  over SSH, and its Databricks login forwards the callback or uses `--host-browser`.
- Sealed `oauth`/`m2m`/`pat` live in the vault only; `--remote` keeps this machine's config, vault and code and sends
  Databricks HTTPS through that host's SOCKS tunnel.
- A dead login sits in `state/harness/cache/login-state/<profile>.json`; doctor, `databricks check --all`, the status
  line and proxy errors report it. Renew via `databricks login --profile <p>`; sealing a login clears it.
- A u2m refresh runs to its vault write; kill mid-exchange loses the login (Refresh & throttling below).

| Topic | Rule |
| --- | --- |
| Pairing & identity | A u2m (`oauth`) row may pair `auth.spClientId` + sealed `DATABRICKS_<PROFILE>_M2M`. Paired rows mint the SP first and fall back to user login with a one-line note on missing/rejected secret; `--user` (overlay `identity: "user"`) forces user login only |
| Grants | Databricks needs use paired SPs; never request grants (full cost-key detail stays in `docs/reference/proxy-and-databricks.md:91`) |
| Browser | Opens only for interactive `databricks login` without a stored SP secret (or with `--user`/`--remote`). `--remote <host>` signs in and seals here (`--host` forwards callback); default remote uses first `CLAUDE_REMOTE_HOST` (unless `--no-browser`, `--paste`, or on that host) |
| Dead login | Stored in `state/harness/cache/login-state/<profile>.json`; reported by doctor, `databricks check --all`, status line and proxy errors. Never re-probed on a timer; sealing a login clears it |
| Refresh & throttling | Background refresh before expiry; callers wait only in the last minute. A single-use u2m refresh runs to its vault write (proxy stop/exit/launcher wait up to 2m15s; kill mid-exchange loses the login — renew via `databricks login --profile <p>`). SP mints/listings retry 3× with `Retry-After`; u2m refresh/code never resends after any HTTP reply; 401/403 adopts a peer-minted token |

## Proxy

```bash
claude-code gateway proxy [--start|--stop|--restart|--status]   # bare = --status
claude-code gateway proxy --serve --scope <team>@<id>           # standing scoped proxy
```

| Topic | Rule |
| --- | --- |
| Direct or proxy | `claude` goes **direct** when the provider speaks `anthropic`, every alias stays on it and no `fallback` is set; a subscription session stays direct even under a fallback ladder, since the proxy disables Remote Control; otherwise through loopback proxy `127.0.0.1:18765` |
| Request path | (1) loopback `Host` + scoped token; (2) resolve model/alias, strip `[1m]`; (3) passthrough `anthropic` or translate Messages ⇄ chat-completions for `openai`; (4) refresh & replay once on 401/403; (5) failover along `fallback` on 429/5xx/connect before first byte; (6) hard-quota 429 demotes opus → sonnet → haiku and holds 30 min; (7) upstream 400 `prompt is too long` → clean `invalid_request_error`, never retried |
| Upstream & daemon | Local-network hostname resolutions refused (literal IP/`localhost` allowed); sends `User-Agent: claude-code/<version> <agent>`. Spawns from installed `bin/claude-code` only; `make install` runs `gateway proxy --restart --if-changed`; streams drain up to 2 min |
| Extended features | `docs/reference/proxy-and-databricks.md`; `databricks api` serving-endpoints output lists creator addresses — keep it on the machine |

Session token lifetime, refusal and fence: `docs/reference/proxy-and-databricks.md` → Session tokens.
