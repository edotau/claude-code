---
name: dbx-expert
description: >-
  Databricks 3-workspace proxy routing, Unity AI Gateway, auth/quota diagnosis (401/403/404/429/503), and platform
  workflows. Use for Databricks CLI/SDK jobs, clusters, Unity Catalog, SQL, DABs, Lakebase, AI Runtime (`air`), or
  proxy routing across `dev`, `qa`, and `prod`.
schema: 1
metadata:
  scope: harness
  paths:
    - "internal/provider/databricks/**"
    - "internal/gateway/**"
    - "internal/ops/usage/**"
    - "internal/provider/**"
    - "internal/proxy/**"
    - "internal/observe/**"
  version: "2.0.0"
---

# Databricks (dbx-expert)

Separate model routing from workspace authentication, then inspect the failing layer. Across all five harness agents
(`claude`, `codex`, `copilot`, `gemini`/`agy`, `opencode`; `pi` is a runner, never an agent), `provider` names an
endpoint platform, `profile` names a workspace account (`dev`, `qa`, `prod`), and `model` is a plain id. Never write
real workspace hostnames or tokens; use `<workspace host>`, `<profile>`, and `@secret:DATABRICKS_<WS>_M2M`.

| Task | Reference |
| --- | --- |
| Diagnose proxy, auth, UC `403`, rollout, `429`, or U2M OAuth failures | [errors](references/errors.md) |
| Compare `/serving-endpoints` vs `/ai-gateway` wires, `/p/<profile>[/g]`, and losses | [wires](references/wires.md) |
| Configure and query Unity AI Gateway (`system.ai.*`), UC grants, and budgets | [unity-gateway](references/unity-gateway.md) |
| Run `bin/databricks` (`-p dev\|qa\|prod`), UC, SQL/`aitools`, DABs, Apps, Lakebase | [cli](references/cli.md) |
| Write Go against a workspace (`databricks-sdk-go`: waiters, pagination, errors, AI Gateway calls) | [sdk](references/sdk.md) |
| Submit, watch, cancel and pull AI Runtime GPU runs (`claude-code databricks air`) | [air](references/air.md) |
| AI Functions via `databricks sql`; one-shot serverless `databricks run` | [ai-functions-compute](references/ai-functions-compute.md) |
| Run CPU benchmarks over a dedicated cluster driver SSH tunnel | [remote-compute](references/remote-compute.md) |

## Three-workspace architecture

`DefaultApp` registers live `databricks`, `gateway`, `usage`, `vault`, `remote`, and `statusline` verbs backed by the
loopback proxy daemon (`127.0.0.1:18765`, `claude-code gateway proxy --status`).

- **Three profiles, zero `gw-*` mirrors, zero `state/databricks/` files:** human flags and the `providers` vault
  overlay hold `dev`, `qa`, and `prod` with plain `workspace_host` (`https://<workspace>.cloud.databricks.com`) and
  plain `m2m.client_id`. Plain metadata keeps `pick.Plan` zero-I/O and keeps non-secrets out of `hooks/mask`.
- **Principal × surface matrix:** each workspace expands internally into up to two runtime principal cells (`(ws,
  m2m)` priority 0 for headless service-principal lead; `(ws, oauth)` priority 1 for user ACLs and its own gateway
  spend-limit capacity; the two swap on WSL or with the routing overlay's `"principal": "oauth"`) across two surfaces:
  `serving` (`databricks-<id>` via `/p/<profile>`) and `gateway` (`system.ai.<id>` via `/p/<profile>/g`).
- **Vault-sealed secrets & hold isolation:** actual secrets (`@secret:DATABRICKS_<WS>_M2M`,
  `@secret:DATABRICKS_<WS>_PAT`, `@secret:DATABRICKS_<WS>_OAUTH`) live only in `state/vault-v1.db` (`claude-code vault
  ls secrets`, `vault ls overlay`). `auth.Cache` keys tokens by `(LoginID, AuthKind)`; `quota.Tracker` isolates holds
  by `(LoginID, AuthKind, Surface, ModelID)`.

## Workspace & credential CLI

```bash
claude-code databricks check [-p dev|qa|prod] [--full] [--all] [--no-discover] [--no-import] [--format text|json]
claude-code databricks login [-p dev|qa|prod] [--user] [--port N] [--no-browser | --paste | --remote HOST]
claude-code databricks profiles [--format text|json]
claude-code databricks import [~/.databrickscfg] [--apply] [--format text|json]
claude-code databricks token [-p dev|qa|prod] [--auth m2m|oauth|pat] [--format text|json]
claude-code databricks api /api/<path> [-p dev|qa|prod]
claude-code databricks sql [<query>] [-p dev|qa|prod] [--file F] [--warehouse ID] [--param k=v]... [--limit N]
claude-code databricks run <file.py|file.sql> [-p dev|qa|prod] [--dep pkg]... [--name slug] [--no-wait]
claude-code databricks air --submit|--status|--logs|--cancel|--pull [-p dev|qa|prod] [--auth m2m|oauth|pat] [flags]
claude-code databricks env [-p dev|qa|prod] [--auth m2m|oauth] [--exec -- <cmd...>]
claude-code databricks credential --host https://<workspace>.cloud.databricks.com
```

- `databricks check` is the one-command setup, health, and discovery umbrella: when needed it auto-imports and seals
  `~/.databrickscfg` into `dev`, `qa`, and `prod` (purging legacy `AI_GATEWAY_GW_*` and `DATABRICKS_DIGITALBTD_*`
  entries), probes `SP`, `OAUTH`, `SERVING`, and `GATEWAY` per workspace (unsigned `u2m` renders `idle` when `m2m` is
  `ok`), and verifies missing/stale catalog models across both `serving` and `gateway` surfaces into
  `state/providers/reach.db` (pass `--full` for non-catalog endpoints, `--all` to force re-probing fresh cells, or
  `--no-discover` / `--no-import` to skip steps).
- `databricks import` remains available for standalone dry-run previews (`databricks import`) or explicit config paths.
- **`bin/databricks` shim (`claude-code install`):** resolves the native vendor CLI, injects minted `DATABRICKS_HOST` +
  `DATABRICKS_TOKEN` (`m2m` -> `oauth`) in memory via `databricks env`, consumes `-p`/`--profile`, scrubs conflicting
  Unified Auth env vars (`DATABRICKS_CONFIG_PROFILE`, `DATABRICKS_CLIENT_ID`, `DATABRICKS_CLIENT_SECRET`,
  `DATABRICKS_AUTH_TYPE`), and sets `DATABRICKS_CLI_DISABLE_TELEMETRY=1`.
- **Unified Tailscale `--remote`:** `claude-code --remote <host> databricks check|login|api` routes both outbound HTTP
  egress (SOCKS5h or `tailnet_exit`) and native OS browser sign-in (`OpenURLForward` on bound port `8020..8040` across
  Windows OpenSSH `wks`, macOS, and Linux, with zero WSL or remote `claude-code` binary dependency). Vault
  `REMOTE_HOST` auto-applies only to interactive `databricks login` browser open; routine `check`/`api`/refresh calls
  run local Go HTTP unless `--remote` is passed.

## Routing, discovery & usage

```bash
claude-code gateway resolve <agent> [--pool databricks|ai-gateway] [--provider databricks|ai-gateway] \
  [-p dev|qa|prod] [--model <plain-id>] [--format json]
claude-code gateway models --discover [--full] [--all] [--group serving|gateway|all]
claude-code usage [--since 7d|30d] [--cost]
claude-code usage sync
```

- `--provider ai-gateway` and `--pool ai-gateway` map onto `provider=databricks` + `surface=gateway` across
  `dev`/`qa`/`prod`. Inspect `hops`, wire, runner, `skipped`, and `reason`; a planned hop is not an inference probe.
- `--pool databricks --fallback pool` combines available serving and gateway cells across all workspace profiles
  and principals, keeping the agent and tier. `--surface serving|gateway` pins one endpoint surface. M2M leads when
  otherwise equally ranked. `gateway models --provider databricks --group tier` lists the combined catalog tiers.
- `databricks login` returns after a successful M2M mint; `--user` explicitly requests U2M sign-in.
- `gateway models --discover` defaults to `--group all` (catalog models across both `serving` and
  `gateway`, skipping cells with a fresh `<7d` non-failed `reach.db` row unless `--all` is passed; pass `--full` for all
  workspace endpoints) and caches per-host Unity AI Gateway listings under `databricks:gateway:<host>` in
  `state/providers/served-cache.json`.
- `usage` and `usage sync` index `state/usage/ledger.jsonl` into `state/usage/ledger.db` using integer micro-USD per
  million tokens, separating API-billed USD from subscription shadow USD.

## Evidence boundaries

- Report observed layers separately: route resolved, token minted, endpoint listed, inference completed, usage logged.
- Once streaming bytes reach the client, the proxy walker cannot retry on another hop; treat truncated streams as
  partial failures.
