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
consistent access. When an SP lacks `EXECUTE` on a model that an interactive user group can call (or vice versa), test
each lane explicitly with `claude-code databricks token -p <profile> --auth m2m|oauth` or inspect cell-level results in
`reach.db`.

## CLI management (`databricks ai-gateway`)

Use `bin/databricks -p <profile>` (in-memory vault auth; see [cli](cli.md)) to inspect or manage AI Gateway endpoints,
guardrails, payload logging, and usage tracking on workspaces where the account/workspace admin enables CLI management:

```bash
databricks ai-gateway -h
claude-code databricks api /api/2.0/ai-gateway/endpoints -p <profile>
```

Check `databricks ai-gateway -h` on the installed CLI binary and `https://docs.databricks.com/llms.txt` for exact
subcommand flags on your CLI version.

## Request tags, budget caps, and `x-databricks-gateway-*` headers

- **Outbound attribution headers:** `upstream/caller.go` forwards optional `Databricks-Ai-Gateway-Request-Tags` and
  `Databricks-Model-Provider-Service` headers on `SurfaceGateway` requests so downstream `system.ai` usage tables carry
  caller tags.
- **Inbound limit headers & isolated holds:** `upstream.ReadGateway` captures `x-databricks-gateway-*` response headers
  (including `x-databricks-gateway-retry-after`) into `meter.GatewayLimits`. Rate-limit `429` responses and
  `$100/user/mo` user/account budget caps record holds in `quota.Tracker.RecordSurfaceHold` scoped strictly to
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
