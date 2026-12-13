# Unity AI Gateway (`system.ai.*`)

Unity AI Gateway exposes foundation and external models registered in Unity Catalog under `system.ai.<id>` across the
three workspace profiles (`dev`, `qa`, `prod`). The harness routes Unity AI Gateway as `SurfaceGateway` on those same
three profiles—there are zero `gw-*` mirror profiles and zero duplicate `AI_GATEWAY_GW_*` vault secrets.

## Routing selectors and principal precedence

Select Unity AI Gateway explicitly or let mixed-surface pools fall back to it:

```bash
claude-code gateway resolve claude --pool ai-gateway -p dev --model <plain-id> --format json
claude-code gateway resolve gemini --provider ai-gateway -p dev --model <plain-id> --format json
claude-code gateway resolve codex --pool databricks --format json
```

- `--pool ai-gateway` and `--provider ai-gateway` both map onto `provider=databricks` + `surface=gateway` across `dev`,
  `qa`, and `prod`.
- When a pool admits both surfaces (`--pool databricks` or `--pool auto`), `internal/provider/routing/pick` scores
  `SurfaceServing` (`databricks-<id>`) ahead of `SurfaceGateway` (`system.ai.<id>`), and within each workspace scores
  `AuthM2M` (`(ws, m2m)` priority 0) ahead of `AuthOAuth` (`(ws, oauth)` priority 1).

## Upstream wires and loopback `/p/<profile>/g`

Unity AI Gateway serves Open Responses, OpenAI Chat, native Anthropic, and native Gemini dialects under
`https://<workspace>.cloud.databricks.com/ai-gateway`:

| Wire (`route.Wire`) | Loopback client path (`/p/<profile>/g` prefix) | Upstream path under `https://<workspace host>/ai-gateway` |
| --- | --- | --- |
| `responses` (Open Responses) | `/p/<profile>/g/v1/responses` | `/mlflow/v1/responses` |
| `openai` | `/p/<profile>/g/v1/chat/completions` | `/mlflow/v1/chat/completions` |
| `anthropic` | `/p/<profile>/g/v1/messages` | `/anthropic/v1/messages` |
| `gemini` | `/p/<profile>/g/v1beta/models/<id>:generateContent` | `/gemini/v1beta/models/system.ai.<id>:generateContent` |
| `gemini` (SSE) | `/p/<profile>/g/v1beta/models/<id>:streamGenerateContent` | `/gemini/v1beta/models/system.ai.<id>:streamGenerateContent?alt=sse` |

`internal/dispatch/launch` sets the `/p/<profile>/g` loopback path tag for `SurfaceGateway` launches so bare-model
clients (such as Antigravity `agy` sending bare `gemini-*` model ids in the URL path) resolve onto `SurfaceGateway`
before model lookup. See [wires](wires.md) for header filtering and `X-Harness-Losses`.

## Unity Catalog grants: SPs vs user groups

Unlike `/serving-endpoints` (which checks workspace `CAN_QUERY` endpoint ACLs), `/ai-gateway` enforces Unity Catalog
privileges on the three-level model object `system.ai.<model>`. An HTTP `403` from `/ai-gateway` means the calling
`m2m` service principal (`<client-id>`) or `oauth` user/group lacks at least one of these three grants:

1. `USE CATALOG` on `CATALOG system`
2. `USE SCHEMA` on `SCHEMA system.ai`
3. `EXECUTE` on `MODEL system.ai.<model>` (or inherited from `SCHEMA system.ai`)

Inspect existing grants via the vendor CLI or a SQL warehouse:

```bash
databricks grants get catalog system -p <profile> -o json
databricks grants get schema system.ai -p <profile> -o json
databricks grants get model system.ai.<model> -p <profile> -o json
```

```sql
SHOW GRANTS ON MODEL system.ai.<model>;

GRANT USE CATALOG ON CATALOG system TO `<principal-or-account-group>`;
GRANT USE SCHEMA ON SCHEMA system.ai TO `<principal-or-account-group>`;
GRANT EXECUTE ON MODEL system.ai.<model> TO `<principal-or-account-group>`;
```

Grant privileges to account-level groups where possible so both service principals and interactive users inherit
consistent access. `CAN_QUERY` on a serving endpoint grants nothing here: a call by three-part name without these
grants is `PERMISSION_DENIED`. When an SP lacks `EXECUTE` on a model that an interactive user group can call (or vice
versa), test each lane explicitly with `claude-code databricks token -p <profile> --auth m2m|oauth` or inspect
cell-level results in `reach.db`.

Services you create under `<catalog>.<schema>` need more:

- Create: `USE CATALOG`, `USE SCHEMA` and `CREATE SERVICE` on the parent. A model-provider destination also needs
  `USE CATALOG`, `USE SCHEMA` and `EXECUTE` on that provider service; inline credentials need `CREATE CONNECTION`; an
  MCP service needs `USE CONNECTION`.
- Change destinations: the owner must hold `CAN_QUERY` on each serving-endpoint destination.
- Revoke one service: revoke `EXECUTE` on it, not the shared `USE CATALOG` or `USE SCHEMA`.

## CLI management (`databricks ai-gateway`)

Use `bin/databricks -p <profile>` (in-memory vault auth; see [cli](cli.md)) to inspect or manage AI Gateway endpoints,
guardrails, payload logging, and usage tracking on workspaces where the account/workspace admin enables CLI management:

```bash
databricks ai-gateway -h
claude-code databricks api /api/2.0/ai-gateway/endpoints -p <profile>
```

Check `databricks ai-gateway -h` on the installed CLI binary and `https://docs.databricks.com/llms.txt` for exact
subcommand flags on your CLI version.

## Querying rules

- `model` is the service's three-part name (`<catalog>.<schema>.<service>`). Through a provider service, `model` is
  the upstream model's name, never the service name.
- Managed paths keep governance. Unmanaged passthrough (for example `openai/v1/images/generations`) is off until enabled
  on the provider service, and then skips usage and cost tracking, token rate limits, model access control and service
  policies.
- A model service that routes to a provider service applies its own rate limits, guardrails, inference table and
  fallbacks; the provider service's copies of those are skipped for that request.
- Sovereign clouds (Azure Government, Azure China, AWS GovCloud) have no `system.ai.<model>` names yet; use
  `databricks-<model>` on `/serving-endpoints`.
- `ai_query` reaches only the `system.ai` services, with usage tracking alone ([ai-functions-compute](ai-functions-compute.md)).

## Rate limits on a service

`config.rate_limits` is an array; each entry needs `key` and `renewal_period`. `requests` and `tokens` are separate
optional limits: `0` denies, an absent field means no limit of that kind. Set `principal` only for one named user,
group or service principal.

```json
{"key": "RATE_LIMIT_KEY_USER_GROUP", "principal": "<group>", "renewal_period": "RATE_LIMIT_RENEWAL_PERIOD_MINUTE",
 "requests": 60, "tokens": 100000}
```

Keys: `RATE_LIMIT_KEY_USER`, `RATE_LIMIT_KEY_USER_GROUP`, `RATE_LIMIT_KEY_SERVICE_PRINCIPAL`, `RATE_LIMIT_KEY_SERVICE`,
`RATE_LIMIT_KEY_USER_DEFAULT`. Periods: `RATE_LIMIT_RENEWAL_PERIOD_MINUTE`, `RATE_LIMIT_RENEWAL_PERIOD_HOUR`. The
`system.ai` services take rate limits and logging without a new service.

## Spend limits and budget alerts

Two account-level controls share the word "budget"; only one blocks.

- **Spend limit (blocks):** a call over it gets `403 PERMISSION_DENIED` with
  `Budget "<name>" (<id>) has reached its limit of $<N>. To continue, contact an admin to increase the budget or use a
  different budget.` Our account's limit `all-users-foundation-model` is $100 a month; it answered that 403 on
  `dev` on 2026-12-13. It counts per principal across the account (`ALERT_CONFIGURATION_SCOPE_TYPE_PER_USER`): the
  user login shows one spend on every workspace, and each workspace's service principal has its own. Every gateway
  path (`anthropic`, `mlflow` chat and responses, `openai` responses and embeddings) counts against it;
  `/serving-endpoints` (`databricks-<id>`) is outside it and is the route in use. Read the caller's own spend with a
  workspace token:

  ```bash
  claude-code databricks env -p <profile> --auth m2m|oauth --exec -- api get /api/ai-gateway/v2/budget-spend-statuses
  ```

  Each `budget_spend_statuses[]` entry has `name` (`.../<budget-id>`) and `alert_spend_statuses[]` with
  `scope_type`, `time_period`, `spend`, `threshold` and `percent_consumed` (decimal strings). `ug usage` reads the same.
- **Budget alert (never blocks):** `databricks account budgets create --json @budget.json --profile <account profile>`
  (`POST /api/2.1/accounts/<account-id>/budgets`, account admin) with `resource_type:
  BUDGET_RESOURCE_TYPE_UNITY_AI_GATEWAY`, filters on `workspace_id` and case-sensitive tags such as
  `databricks-product`, and an alert of `time_period: MONTH`, `trigger_type: CUMULATIVE_SPENDING_EXCEEDED`,
  `quantity_type: LIST_PRICE_DOLLARS_USD`, `action_type: EMAIL_NOTIFICATION`. It sends mail only. A serverless budget
  policy (`databricks account budget-policy`) does not alert on gateway spend.

## Request tags and `x-databricks-gateway-*` headers

- **Outbound attribution headers:** `upstream/caller.go` forwards optional `Databricks-Ai-Gateway-Request-Tags` and
  `Databricks-Model-Provider-Service` headers on `SurfaceGateway` requests so downstream `system.ai` usage tables carry
  caller tags.
- **Inbound limit headers & isolated holds:** `upstream.ReadGateway` captures `x-databricks-gateway-*` response headers
  (including `x-databricks-gateway-retry-after`) into `meter.GatewayLimits`. Rate-limit `429` responses and spend-limit
  `403` responses record holds in `quota.Tracker.RecordSurfaceHold` scoped strictly to
  `(databricks·<ws>, <auth>, gateway[, <model>])`. A capped `oauth` user cell never blocks the `(databricks·<ws>, m2m,
  gateway)` service principal or `/serving-endpoints`. See [errors](errors.md).

## Per-host discovery (`databricks check` / `gateway models --discover`)

Different workspaces (`dev`, `qa`, `prod`) can expose different `system.ai.*` catalogs and UC grants. `claude-code
databricks check` verifies missing/stale catalog models across both `serving` and `gateway` automatically; for standalone
gateway discovery:

```bash
claude-code databricks check
claude-code gateway models --discover
claude-code gateway models --discover --full --all
claude-code gateway models -p dev --format json
```

- Listings cache per workspace host under `databricks:gateway:<host>` in `state/providers/served-cache.json`.
- Live probes verify each `(Profile, Auth, GroupGateway)` cell and write results to `state/providers/reach.db`, while
  `internal/gateway/verified.go` normalizes any legacy `gw-*` rows during reads.
