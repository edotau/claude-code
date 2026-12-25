# Databricks error diagnosis

Locate the failing boundary before rotating credentials or changing models: loopback proxy (`127.0.0.1:18765`), token
minting (`internal/provider/auth`), Serving Endpoints (`/serving-endpoints`), or Unity AI Gateway (`/ai-gateway`).
Record HTTP status, classified `<kind>/<reason>`, surface, auth lane (`m2m` vs `oauth`), and `Retry-After`. Redact real
workspace hostnames and never echo response tokens; use `<workspace host>` and `<profile>` (`dev`, `qa`, `prod`).

## Layer symptom table

| Status & origin | Classified distinction | Next action |
| --- | --- | --- |
| `401` loopback proxy | Missing or expired session `cct_` token | Inspect client base URL, `gateway proxy --status`, and dispatch launch env. |
| `403` loopback proxy | Non-loopback `Host` or cross-origin browser header | Point client at `127.0.0.1:<port>` without browser `Origin` headers. |
| `404` loopback proxy | Unknown wire suffix or malformed `/p/<profile>[/g]` tag | Compare client URL against [wires](wires.md). |
| `503` loopback proxy | All ladder hops held (`Retry-After` set), zero hops, or retiring daemon | Inspect `Retry-After`, run `gateway resolve --format json`, check holds. |
| `401` upstream | Expired, revoked, or misbound workspace Bearer token | Run `claude-code databricks token -p <profile> --auth m2m\|oauth`. |
| `403` `/serving-endpoints` | `PERMISSION_DENIED`: principal lacks `CAN_QUERY` on endpoint ACL | Check endpoint ACLs for the active `m2m` SP or `oauth` user. |
| `403` naming `ai gateway` | `fatal/gateway_only`: endpoint requires Unity AI Gateway surface | Route via `--pool ai-gateway` or `/p/<profile>/g` (`system.ai.<id>`). |
| `403` `/ai-gateway` | Missing Unity Catalog `USE CATALOG`, `USE SCHEMA`, or `EXECUTE` grant | Inspect UC grants on `system`, `system.ai`, and `system.ai.<model>`. |
| `403` `/ai-gateway` `PERMISSION_DENIED`, body `Budget "<name>" (<id>) has reached its limit of $<N>` | `quota/budget_exceeded` (`upstream/classify.go` matches `reached its limit`): a per-principal spend limit | Holds `(databricks·<ws>, <auth>, gateway)` 30m; `/serving-endpoints` stays live; an account admin raises the limit, or it resets monthly. |
| `403` `/ai-gateway` with `CAN_QUERY` held | `CAN_QUERY` on a serving endpoint grants nothing on a `<catalog>.<schema>.<service>` name | Grant UC privileges ([unity-gateway](unity-gateway.md) → Grants). |
| `404` / `410` upstream | `unserved`: endpoint absent or deleted in that workspace | Compare `databricks check -p <profile>` and `gateway models`. |
| `400` `is deprecated` | `unserved/deprecated`: retired model endpoint (24h model cooldown) | Switch to a current plain model id in the catalog. |
| `400` context length | `context`: prompt + `max_tokens` exceeds model context window | Shrink prompt/history or pick a model with a larger verified window. |
| `400` request field | `usage`: unsupported schema keyword, beta header, or parameter | Check `X-Harness-Losses`, `HeadersDrop`, and wire dialect in [wires](wires.md). |
| `429` `/serving-endpoints` | `rate_limit` or `rate_limit/tpm` on serving endpoint | Walker moves on; hold scopes to `(databricks·<ws>, <auth>, serving[, <model>])`. |
| `429` `/ai-gateway` | `rate_limit` or `quota` (`x-databricks-gateway-*`; a service's `config.rate_limits`) | Hold isolates to `(databricks·<ws>, <auth>, gateway)`; sibling lane stays live. |
| `429` vector search query | PAT or workspace-URL route, capped at a few tens of QPS | Query the index URL with service-principal OAuth; wait for `SCALING_CHANGE_APPLIED`. |
| `502` / `503` / `529` upstream | `rate_limit` (with `Retry-After`) or `upstream` transient overload | Check `state.config_update` for active rollout; walker tries next hop. |
| `504` / stalled stream | `timeout` or `InactivityTimeout` transport cutoff | Distinguish cold endpoint startup from mid-stream stall. |

## Loopback proxy vs upstream failures

`internal/proxy/daemon` authenticates the local client before invoking the route planner:

- **Loopback `401`:** the request lacked a valid harness session `cct_` credential. Workspace tokens in
  `state/vault-v1.db` were not tested; rotating `m2m` or `oauth` credentials will not fix a missing `cct_` header.
- **Loopback `503`:** when every candidate hop in `route.RoutePlan` is under an active rate-limit or quota hold, the
  daemon returns `503` with `Retry-After` set to the soonest hold expiration (`Walker.RetryAfter`). When the planner
  produces zero hops, run `claude-code gateway resolve <agent> --pool databricks --format json` and inspect `skipped`.

## Explicit `403` split: Serving ACLs vs Unity Catalog grants

Serving Endpoints and Unity AI Gateway enforce two separate authorization models on `<workspace host>`:

1. **Serving Endpoints (`/serving-endpoints` -> `PERMISSION_DENIED`):** governed by workspace object ACLs. The calling
   principal (`m2m` service principal `<client-id>` or `oauth` user) needs `CAN_QUERY` (or `CAN_MANAGE`) on that
   serving endpoint:

   ```bash
   databricks serving-endpoints get <endpoint-name> -p <profile> -o json
   databricks permissions get serving-endpoints <endpoint-id> -p <profile> -o json
   ```

2. **Unity AI Gateway (`/ai-gateway` -> `403`):** governed by Unity Catalog privileges on `system.ai.<model>`, not
   workspace serving-endpoint ACLs. The active `m2m` service principal or `oauth` user (or an account group containing
   that principal) must hold all three privileges:
   - `USE CATALOG` on `CATALOG system`
   - `USE SCHEMA` on `SCHEMA system.ai`
   - `EXECUTE` on `MODEL system.ai.<model>` (or inherited from `SCHEMA system.ai`)

   Refreshing the same token never resolves a missing UC grant. Because `auth.Cache` and `pick` keep `(ws, m2m)` and
   `(ws, oauth)` separate, verify which principal failed and check grants in [unity-gateway](unity-gateway.md).

## Endpoint readiness and zero-downtime rollouts

Do not treat endpoint existence or `state.ready == "READY"` alone as full operational health. Inspect both fields on
`claude-code databricks check -p <profile> --format json` or `databricks serving-endpoints get <name> -p <profile>`:

- `state.ready`: `READY` vs `NOT_READY`. Only `READY` endpoints enter active serving inventory.
- `state.config_update`: `NOT_UPDATING`, `IN_PROGRESS`, `UPDATE_FAILED`, or `UPDATE_CANCELED`.

During a zero-downtime update, an endpoint continues answering from its prior served entity while
`state.config_update == "IN_PROGRESS"`. Elevated `502`/`503` rates, cold-start latency spikes, or unexpected wire/schema
behavior during a rollout correlate with `IN_PROGRESS` or `UPDATE_FAILED`.

- A provisioned-throughput endpoint can stay `NOT_READY` for up to 30 minutes after a create or update. Read
  `databricks serving-endpoints build-logs <name> <entity> -p <profile>`; `<entity>` is `served_entities[].name` from
  `get`.
- An endpoint deployed by a service principal (a bundle or job deploy) is missing from the Serving UI, whose filter
  defaults to "Owned by me". `databricks serving-endpoints list` always shows it.
- A vector search index on an endpoint with no other active index can sit in `PROVISIONING_ENDPOINT` for 5-15 minutes
  while the endpoint reports `ONLINE`. Done means `status.detailed_state` contains `ONLINE` and not `FAILED`; `ready`
  is also true for `ONLINE_PIPELINE_FAILED`.

## Surface and principal hold isolation

`internal/provider/routing/quota.Tracker` keys holds by `(LoginID, AuthKind, Surface, ModelID)`:

- **Gateway headers and spend limits:** `upstream.ReadGateway` parses `x-databricks-gateway-*` headers (including
  `x-databricks-gateway-retry-after`) on `SurfaceGateway` hops; a spend limit arrives as the `403` above.
- **No cross-surface or cross-principal bleed:** a `429` or spend-limit `403` hold on
  `(databricks·dev, oauth, gateway)` holds only the `oauth` gateway cell on `dev`. Headless `(databricks·dev, m2m,
  gateway)` and both principals on `(databricks·dev, *, serving)` remain eligible.
- **TPM vs login-wide `429`:** a `429` whose body names `tokens per minute` classifies as `rate_limit/tpm` and scopes
  to that specific `ModelID`; a general `429` holds the `(LoginID, AuthKind, Surface)` cell until `Retry-After`.
- **Move-on boundaries:** the ladder walker advances to the next planned hop on `auth`, `rate_limit`, `quota`,
  `upstream`, and `timeout` unless `x-should-retry: false` (`should_not_retry`) is set or response body bytes have
  already streamed to the client. `unserved` (`404`/`410`/`deprecated`) records a 24-hour model cooldown.

## Hardened U2M OAuth and corporate transport diagnosis

When `claude-code databricks login` or background token acquisition fails, check the transport and OIDC steps in order:

1. **OIDC discovery (`.well-known`):** `Acquirer` fetches
   `https://<workspace host>/oidc/.well-known/oauth-authorization-server`. HTTP `404` returns `ErrOAuthNotSupported`
   (U2M OAuth is disabled on that workspace; use `m2m` or `pat`). Transient network/`5xx` errors fall back to
   `/oidc/v1/authorize` and `/oidc/v1/token`. If `u2m.group_id` is configured, `assume_group` is appended and the
   callback `iss` parameter is verified against `<workspace host>`. If `u2m.login_hint` is configured (the account's
   sign-in name, on the provider's `auth.u2m` for every workspace or on one profile's), `login_hint` is appended so a
   browser signed in to several accounts pre-selects that one and shows no account picker. If the provider's
   `u2m.browser_profile` names a profile directory, the sign-in opens in that Microsoft Edge profile where the browser
   machine is WSL with Edge installed (`browser.OpenURLProfile` locally, `remote.OpenURLForwardProfile` over ssh), so
   it keeps one account's session apart from the everyday profile; with no Edge, or on a Windows OpenSSH or macOS
   browser machine, the default browser opens as before. A name outside letters, digits, spaces, `_` and `-` is
   refused and the URL is printed instead.
2. **Callback port fallback (`8020..8040`):** when `--port` (or `RedirectPort`) is unset, the local PKCE listener binds
   the first free TCP port in `8020..8040` and passes that exact port to the local browser opener or Tailscale
   `OpenURLForward` (`-R <port>:127.0.0.1:<port>`). Pre-channel constant-time CSRF `state` verification ignores stray
   browser `/favicon.ico` hits without deadlocking the callback listener.
3. **5-minute proactive refresh with `>30s` fallback:** under the SQLite `state/vault-v1.db` write lock, `Acquirer`
   refreshes U2M tokens when `< 5m` validity remains. If the token endpoint fails transiently while the sealed access
   token still has `> 30s` remaining before expiry, `Acquirer` logs the refresh failure and serves the still-valid
   token so in-flight dispatches continue uninterrupted.
4. **macOS `CABundle` `RootCAs`:** Darwin ignores `SSL_CERT_FILE` unless roots are loaded into `TLSClientConfig.RootCAs`.
   `internal/platform/httpx` merges `x509.SystemCertPool()` with `state/certs` (`claude-code doctor ca-bundle`). For
   `x509: certificate signed by unknown authority`, check `claude-code doctor ca-bundle`.
5. **Corporate `https://` proxy & stream timeouts:** `httpx.ProxyOptions` resolves vault `CORP_PROXY` +
   `CORP_NO_PROXY` or an active Tailscale SOCKS5h egress tunnel per client without mutating process env. When
   `ProxyURL` uses `https://`, `httpx` sets an empty `TLSNextProto` map to force HTTP/1.1 (avoiding Go #26479 HTTP/2
   proxy framing failures). Response bodies wrap in an activity-extending `InactivityTimeout` reader so active long
   generations do not hit a fixed wall-clock deadline.
