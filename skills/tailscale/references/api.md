# Tailscale API

The REST surface is large and changes. Treat the examples as orientation and fetch
<https://tailscale.com/docs/reference/tailscale-api> for exact shapes, parameters and fields. Calls that write
(authorize, expire, delete, policy updates, key creation) change the tailnet: the owner approves them.

## Mental model

- **Base URL** `https://api.tailscale.com/api/v2`. Tailnet endpoints take `{tailnet}`; `-` means the caller's default
  tailnet (`/tailnet/-/devices`).
- **Authentication**:
  - API access tokens (`tskey-api-...`) belong to a user, come from the admin console and expire in 1 to 90 days.
  - OAuth client credentials (`tskey-client-...`) are scoped to a machine (`devices:read`, `devices:write`,
    `dns:read` and others) and exchanged for short-lived access tokens.
  - Trust credentials delegate fine-grained access limited by key and value claims.
- **Bodies** are JSON; the policy endpoint takes HuJSON (comments and trailing commas allowed).
- **No pagination**: lists return everything. No published rate limit, but back off on HTTP 429.

## Canonical shapes

### Authenticate

```bash
curl -u "$TOKEN:" https://api.tailscale.com/api/v2/tailnet/-/devices                       # Basic, any token
curl -H "Authorization: Bearer $TOKEN" https://api.tailscale.com/api/v2/tailnet/-/devices  # Bearer
curl -X POST https://api.tailscale.com/api/v2/oauth/token \
  -d "client_id=$CLIENT_ID" -d "client_secret=$CLIENT_SECRET" -d "grant_type=client_credentials"
```

Keep tokens in the vault and pass them through the environment of one command; never print or commit them.

### Device endpoints

| Call | Purpose |
| --- | --- |
| `GET /tailnet/-/devices` | List: `id`, `hostname`, `addresses`, `tags`, `os`, `lastSeen` |
| `GET` / `DELETE /device/{id}` | Read or delete one device |
| `POST /device/{id}/authorized` `{"authorized": true}` | Authorize or deauthorize |
| `POST /device/{id}/expire` | Expire the device key, forcing a new sign-in |
| `POST /device/{id}/tags` `{"tags": [...]}` | Replace the tags |

### Create an auth key

```bash
curl -X POST -u "$TOKEN:" -H "Content-Type: application/json" \
  -d '{"capabilities":{"devices":{"create":{"reusable":true,"ephemeral":true,"preauthorized":true,
       "tags":["tag:ci"]}}},"expirySeconds":86400,"description":"CI runner key"}' \
  https://api.tailscale.com/api/v2/tailnet/-/keys
```

The key value is returned once.

### Read and update the policy file

```bash
curl -u "$TOKEN:" https://api.tailscale.com/api/v2/tailnet/-/acl      # HuJSON plus an ETag header
curl -X POST -u "$TOKEN:" -H "Content-Type: application/json" -H "If-Match: \"$ETAG\"" \
  -d @policy.json https://api.tailscale.com/api/v2/tailnet/-/acl
curl -X POST -u "$TOKEN:" -H "Content-Type: application/json" \
  -d '{"src":"alice@example.com","dst":"tag:server"}' https://api.tailscale.com/api/v2/tailnet/-/acl/preview
```

## Patterns

- **Atomic policy updates**: send `If-Match` with the ETag from the read; without it a concurrent edit is overwritten
  silently.
- **Remove stale devices**: list, filter on `lastSeen`, `DELETE /device/{id}`, slow down on 429.
- **A device id locally**: `tailscale status --json` is faster than an API call.
- **Programmatic approval**: a webhook on `nodeNeedsApproval`, a check against outside state, then
  `POST /device/{id}/authorized`.

## Current information

Fetch rather than reconstruct endpoint details, OAuth scope names, webhook payloads and signatures, or log fields.

- REST reference: <https://tailscale.com/docs/reference/tailscale-api>
- OAuth clients (scopes, secrets): <https://tailscale.com/docs/features/oauth-clients>
- Trust credentials: <https://tailscale.com/docs/reference/trust-credentials>
- Webhooks: <https://tailscale.com/docs/features/webhooks>
- Rotate a webhook signing secret: <https://tailscale.com/docs/features/webhooks/how-to/rotate-webhook-secret>
- Logging overview: <https://tailscale.com/docs/features/logging>
- Configuration audit logs: <https://tailscale.com/docs/features/logging/audit-logging>
- Network flow logs: <https://tailscale.com/docs/features/logging/network-flow-logs>
- Log streaming (SIEM, S3): <https://tailscale.com/docs/features/logging/log-streaming>
- Streaming event schema: <https://tailscale.com/docs/reference/logging-streaming-events>
- `tsnet` Server API: <https://tailscale.com/docs/reference/tsnet-server-api>
