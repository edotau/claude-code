---
scope: harness
paths:
  - "internal/store/vault/**"
  - "internal/provider/**"
  - "internal/proxy/**"
  - "internal/hooks/**"
  - "internal/ops/**"
  - "internal/platform/redact/**"
  - "internal/core/reach/**"
  - "internal/gateway/vault.go"
  - "internal/gateway/gateway.go"
---

# Credentials, Vault, and Loopback Proxy

Core invariants for `vault` storage (`internal/store/vault`), output redaction (`hooks/mask` and `doctor mask`),
credential exposure labels (`internal/core/reach`), and the loopback proxy (`internal/proxy`).

## Vault (`store/vault` and `claude-code vault`)

`vault` is the single name for sealed credential, environment, and JSON overlay storage (`state/vault-v1.db`). `secret` is
only the ordinary noun for one AES-256-GCM sealed value inside the vault (`@secret:<NAME>`). Nothing is named
`secrets`: no package, hook module, CLI verb, or state file.

| Topic | Rule |
| --- | --- |
| Storage buckets | `state/vault-v1.db` holds four buckets: sealed `secrets` (AES-256-GCM with per-vault `vault_id` and `kid`), plain `env` (`--env`), named JSON `overlay` (`providers`, `models`, `routing`, `capabilities`, `shell-rules`), and `backups` |
| Root key order | 32-byte key resolved via `CLAUDE_CODE_VAULT_KEY` -> OS keyring (`claude-code`) -> `key_command` -> generated key on `vault init`; `claude-code vault rotate-key` mints a new `kid` and re-seals all entries |
| Source precedence | Provider auth (`internal/provider/auth`) resolves in order: process env -> sealed vault entry -> `auth.file` -> `auth.command` (cached 5 minutes, re-run on 401/403); `cli` profiles use the vendor CLI login. `auth.Cache` partitions in-memory and vault cache entries by `(LoginID, AuthKind)` (`token/<login>:<auth>` and `failure/<login>:<auth>`), so workspace `m2m` and `oauth` principals never overwrite or back off each other. A user sign-in whose refresh the provider refuses (`ErrNeedsLogin`) rests for one hour (`Slot.LoginHold`) while the paired service principal serves |
| Child scrub | `internal/platform/proc` scrubs `CLAUDE_CODE_VAULT_KEY` and cross-vendor credentials from child environments; Anthropic credentials never pass to non-Claude external agents |

```bash
claude-code vault init [--vault <db>] [--format text|json]
claude-code vault set <NAME> [VALUE] [--env]
claude-code vault get <NAME> [--env] [--export]
claude-code vault rm <NAME> [--env]
claude-code vault ls [secrets|env|overlay|backups] [--format text|json]
claude-code vault overlay <--get|--set|--rm> <NAME> [JSON]
claude-code vault rotate-key [--format text|json]
claude-code vault import --from <src-vault.db> [--names a,b]
claude-code vault pull <NAME>... --from <host> [--format text|json]
claude-code vault push <NAME>... --to <host,host> [--format text|json]
```

`vault push` and `vault pull` transfer only explicitly named `<NAME>...` entries (secret, else
env) — never the whole vault, because environment-specific entries such as `REMOTE_HOST` differ by machine. Values
travel over ssh stdin/stdout in memory only. On macOS over ssh, locked-keychain reads and seals delegate automatically
through the login-session daemon's same-UID `mask.sock` (`POST /vault/key`, `POST /vault/seal`) without needing
`security unlock-keychain`. `remote` reaches a peer whose MagicDNS name does not resolve here (WSL behind Windows'
Tailscale) by its tailnet IP, with `HostKeyAlias` set to the MagicDNS name.

`vault get` shows a secret only on a terminal; a pipe gets `[redacted: N bytes]`. `vault get <NAME> --export` is the
owner's one exception (2026-12-08): it prints `NAME=value` to any reader, for a program that must hold the token
itself (the VS Code task board's `lib/vault.js` reads each `claudeCodeAgents.vaultEnv` name this way and sets the
missing ones in the extension host env and the integrated terminals, in memory only).

## Masking (`hooks/mask` and `doctor mask`)

- **Output redaction (`hooks/mask`):** the `mask` hook module in `internal/hooks` wraps tool and transcript streams
  through `internal/platform/redact` so sealed values and tokens are masked in output and never printed in plaintext.
- **Mask check (`doctor mask`):** `claude-code doctor mask` checks that the built-in scrubber and `mask.sock` mask a
  token-shaped sample; it only reads. Never print raw credential bytes in CLI output or logs.

## Closed Inventory and Exposure Labels (`internal/core/reach`)

Availability is a closed list (`reach.Inventory`) built from `LoginState` (`state/providers/login-state.json`),
`ServedModel` cache (`state/providers/served-cache.json`), and for Databricks the verified profile x model matrix in
`state/providers/reach.db` (`claude-code gateway models --discover`, covering `serving` and `gateway` groups). Every
`ReachEntry` carries an `Exposure` label:

- `Exposure: real_credential` (`exposure: "real_credential"`) — the child process receives a direct provider credential
  (such as a direct `SurfaceDirect` route or `--direct`).
- `Exposure: proxy` (`exposure: "proxy"`) — the child talks to the loopback proxy using a scoped session token while
  the proxy holds the upstream credential.
- `Exposure: none` (`exposure: "none"`) — no credential is exposed.

Per R40, `Exposure: real_credential` is descriptive metadata on `ReachEntry` and `RoutePlan`; it never blocks or
refuses a direct route.

## Loopback Proxy (`claude-code gateway`)

```bash
claude-code gateway resolve <agent> [--provider P] [--profile P] [--model M] [--runner R] [--tier T] [--format text|json]
claude-code gateway proxy [--serve] [--addr 127.0.0.1:18765] [--status] [--stop] [--restart] [--if-changed] [--autostart]
```

- **Network env (owner, 2026-12-10):** launches and the proxy itself get the CA bundle from `state/certs`
  (`paths.CABundle`) and, while the vault's `CORP_PROXY` works as a proxy, `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` from
  `CORP_PROXY`/`CORP_NO_PROXY` (loopback always in `NO_PROXY`); off that network, where the name can lead to a public
  web server, nothing is set (`internal/gateway/certs.go`). A running process checks again every 30 s and goes direct
  while that proxy does not work (`httpx.OptionalProxy`, owner, 2026-12-23). An explicit proxy variable in settings, the
  vault or the shell wins and is never skipped, unless it names the same host and port as `CORP_PROXY`: a session
  inherits that value from the harness, so the two cannot be told apart.

| Component | Role |
| --- | --- |
| `internal/proxy/daemon` | Loopback listener on `127.0.0.1:18765`, scoped session tokens (`SessionClaims.Profiles`, confined by `admitClaimed`), graceful stream drain |
| `internal/proxy/msg` & `dialect` | Neutral message model and wire translation across `anthropic`, `openai`, `responses`, `gemini`, and `invocations` |
| `internal/proxy/upstream` | Upstream HTTP caller, auth header injection from `provider/auth`, status/error classification |
| `internal/proxy/ladder` | Ordered hop failover across `RoutePlan.Hops` (`lead`, `pin`, `sibling`, `agent`, `overflow`, `local`) before first response byte; Databricks workspaces try `m2m` service principals before paired `oauth` user sign-ins |
| `internal/proxy/builtin` | Proxy-executed built-in tools |
| Databricks serving & gateway | Three workspace profiles (`dev`, `qa`, `prod`) serve `/serving-endpoints` (`SurfaceServing`, `databricks-<id>`, `/p/<profile>`) and `/ai-gateway` (`SurfaceGateway`, `system.ai.<id>`, `/p/<profile>/g`), with `bin/databricks` fed in memory via `claude-code databricks env --exec` and zero `state/databricks/` shadow files |
