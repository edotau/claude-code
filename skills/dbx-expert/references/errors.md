# Databricks request errors

Find the origin before changing a credential: local listener, credential mint, serving listing, or upstream inference.
Record status, model, wire, time and retry metadata. Use profile/host placeholders and omit response bodies and tokens.
The classifier and daemon below exist in source; the current CLI does not wire a usable proxy controller.

| Symptom | Likely distinction | Next action |
| --- | --- | --- |
| 401 from upstream | Expired or rejected credential, wrong identity | Compare auth kind and credential source. |
| 401 from loopback | Missing or invalid session credential | Check the client base URL and launch context. |
| 403 from one endpoint | Identity lacks endpoint access | Compare workspace and endpoint permissions. |
| 403 from loopback | Non-loopback Host header | Correct the client's destination/Host pairing. |
| 404 from upstream | Endpoint id absent in that workspace | Compare the serving listing and requested id. |
| 404 from loopback | Unrecognized proxy path | Compare the paths in [wires](wires.md). |
| 429 | Rate limit or quota exhaustion | Read the classified kind and `Retry-After`. |
| 503/502 from upstream | Overload, scaling or transient service failure | Compare other endpoints and retry metadata. |
| 503 from loopback | Draining listener or planner has no route | Inspect origin and route-plan reason. |
| 400 naming context length | Input exceeds the model window | Reduce the prompt or choose a larger known window. |
| 400 naming a request field | Payload/wire mismatch | Compare native and translated request capabilities. |
| Stream ends early | Transport failure or upstream ended incompletely | Preserve partial-result status and origin. |
| Slow first token | Cold endpoint, large prompt or contention | Separate startup delay from generation throughput. |
| Raw tool markup in text | Model/wire did not yield structured tool calls | Inspect the wire and model capability. |

## Authentication

`internal/provider/inventory/errors.go` normally classifies 401 and 403 as `auth`. The proxy's classifier refines
403 containing `ai gateway` into `fatal/gateway_only`; renewing the same login does not fix that access mismatch.
A 400 naming an invalid token can also classify as auth. Credential acquisition errors occur before inference.

The walker can discard a cached credential and retry once when its sender supplies a refresh callback. That is not
a general promise that every credential can refresh, or that a user browser login can run headlessly. Static key/PAT
source order is environment, vault, command; M2M uses registry/vault with INI fallback.

Use the vendor identity command in [cli](cli.md) to examine the vendor login. Its success is not a harness SP check.
A harness route preview is also not a login check:

```bash
claude-code gateway resolve <agent> --provider databricks --profile <profile> --model <model> --format json
```

## Missing or deprecated endpoints

The shared classifier maps 404/410 to `unserved`, and recognizes not-found/not-ready wording on relevant 400/404
responses. The proxy also maps a 400 containing `is deprecated` to `unserved/deprecated`.
The walker records a 24-hour model cooldown when that failure reaches its state recorder. It does not maintain an
operator-editable discovery drop list. An unserved response is not among the ordinary move-on failure kinds.

Refresh the vendor endpoint metadata and compare exact ids, readiness and workspace. The harness check implementation
lists endpoints and probes credentials, not model output. Its cached fallback is not fresh success.

## Rate limits and transient service failures

A plain rate-limit 429 is login-wide in the walker. `tokens per minute` makes it model-specific. Body text about
quota or billing can instead classify as `quota`; this is not the same as a temporary requests-per-minute limit.
A 503/529 carrying `Retry-After` classifies as `rate_limit`; other 5xx are transient. HTTP 504 classifies as timeout.
Use the actual response's retry information rather than an old fixed-delay recipe.

The walker tries another planned target for auth, rate limit, quota, transient failure or timeout when possible.
`x-should-retry: false` suppresses ordinary move-on behavior. Once response bytes have been written, the walker
stops retrying: combining a second answer with a partial first answer would not produce a valid stream.

## Confirm the diagnosis

Separate route planning, credential acquisition, endpoint listing, completed inference and recorded usage.
The CLI has a route preview but no runnable model dispatch. State which evidence is still absent rather than
claiming a listing or a preview proved end-to-end recovery. Preserve the observed failure kind in the handback.
