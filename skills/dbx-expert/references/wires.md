# Databricks wires, path tags, and request fitting

Evaluate three wire coordinates independently: the client's loopback wire, the route hop's surface (`serving` vs
`gateway`), and the upstream URL assembled for `<workspace host>`. Agent id (`claude`, `codex`, `copilot`, `gemini`,
`opencode`), runner (`cli`, `pi`, `serve`, `sdk`), and wire (`anthropic`, `openai`, `responses`, `gemini`) are distinct
axes; never infer a wire from the agent name alone.

## Serving Endpoints vs Unity AI Gateway upstream URLs

Both surfaces share the three workspace profiles (`dev`, `qa`, `prod`) and dual principal cells (`m2m`, `oauth`), but
target different base URLs and served model naming templates on `https://<workspace>.cloud.databricks.com`:

| Surface | Model naming | Wire | Upstream URL on `<workspace host>` |
| --- | --- | --- | --- |
| `serving` | `databricks-<id>` | `anthropic` | `/serving-endpoints/anthropic/v1/messages` |
| `serving` | `databricks-<id>` | `openai` | `/serving-endpoints/chat/completions` |
| `serving` | `databricks-<id>` | `responses` | `/serving-endpoints/responses` |
| `serving` | `databricks-<id>` | `gemini` | `/serving-endpoints/gemini/v1beta/models/databricks-<id>:generateContent` |
| `serving` | `databricks-<id>` | `gemini` (SSE) | `/serving-endpoints/gemini/v1beta/models/databricks-<id>:streamGenerateContent?alt=sse` |
| `serving` | `<endpoint-name>` | `invocations` | `/serving-endpoints/<endpoint-name>/invocations` |
| `gateway` | `system.ai.<id>` | `responses` | `/ai-gateway/mlflow/v1/responses` |
| `gateway` | `system.ai.<id>` | `openai` | `/ai-gateway/mlflow/v1/chat/completions` |
| `gateway` | `system.ai.<id>` | `anthropic` | `/ai-gateway/anthropic/v1/messages` |
| `gateway` | `system.ai.<id>` | `gemini` | `/ai-gateway/gemini/v1beta/models/system.ai.<id>:generateContent` |
| `gateway` | `system.ai.<id>` | `gemini` (SSE) | `/ai-gateway/gemini/v1beta/models/system.ai.<id>:streamGenerateContent?alt=sse` |

`WireInvocations` (`/<model>/invocations`) describes custom MLflow pyfunc or non-chat serving endpoints; discovery marks
non-chat endpoints untested and excludes them from conversational agent codecs.

Vendor SDK clients pointed at the gateway directly take these base URLs on `<workspace host>`: OpenAI
`/ai-gateway/openai/v1` (`responses`, `chat/completions`, `embeddings`), Anthropic `/ai-gateway/anthropic` (no `/v1`;
the SDK appends it, and it has no Responses API), Gemini `/ai-gateway/gemini/v1beta/models/<model>:generateContent`.

**Antigravity 60 s header cutoff:** `agy` drops and retries a request when no response headers arrive within 60 s.
For a Gemini-wire stream still waiting on its upstream (or in a retry pause) at 30 s, the walker sends `200
text/event-stream` and a `: keepalive` comment every 15 s (`earlyHeadersAfter`, `clientWriter.whileWaiting` in
`ladder/stream.go`). Failover still runs, since a comment is no answer; a failure after that arrives as a final
`data: {"error": ...}` event, and the ledger row keeps the error status. Other wires keep headers until the upstream
answers.

## Loopback proxy path tags: `/p/<profile>` vs `/p/<profile>/g`

The loopback proxy daemon (`internal/proxy/daemon`) accepts optional path prefixes `/p/<profile>[/g]`, `/d/<dispatch>`,
and `/s/<slot>` ahead of the client wire endpoint (`/v1/messages`, `/v1/chat/completions`, `/v1/responses`,
`/codex/v1/responses`, `/v1beta/models/<model>:generateContent`, `/v1beta/models/<model>:streamGenerateContent`):

- **`/p/<profile>` (`SurfaceServing` default):** pins or prefers workspace `<profile>` (`dev`, `qa`, or `prod`) on the
  Serving Endpoints surface (`/serving-endpoints`), unless the payload/path explicitly names a `system.ai.<id>` model.
- **`/p/<profile>/g` (`SurfaceGateway` tag):** explicitly selects `SurfaceGateway` (`/ai-gateway`) on `<profile>`.
  `internal/dispatch/launch` emits `/p/<profile>/g` whenever a launch targets `SurfaceGateway`. Clients whose native
  wire sends bare model ids in the URL path—such as Antigravity (`agy`) requesting
  `/p/dev/g/v1beta/models/gemini-2.5-pro:streamGenerateContent` without a `system.ai.` prefix—route directly to Unity
  AI Gateway on `dev`, `qa`, or `prod` without needing legacy `gw-*` mirror profiles.

## Request headers and beta filtering

`internal/proxy/upstream/caller.go` sanitizes and enriches outbound headers per hop:

- **Unity AI Gateway headers:** forwards optional `Databricks-Ai-Gateway-Request-Tags` (request attribution tags for
  gateway usage logs) and `Databricks-Model-Provider-Service` when supplied by the client or endpoint config.
- **Experimental Anthropic betas:** `EndpointSpec.HeadersDrop` strips unsupported beta tokens from `anthropic-beta`
  before calling Databricks (`advanced-tool-use-2025-11-20`, `advisor-tool-2026-03-01`, `context-1m-*`,
  `extended-cache-ttl-2025-04-11`, `fast-mode-*`, `message-threads-*`, `redact-thinking-*`), preventing upstream
  `400` rejections while preserving supported beta flags.
- **Principal binding:** `Caller.Do` acquires the hop's exact `Auth` lane (`m2m` or `oauth`) and verifies
  `token.VerifyBinding(provider, profile, targetHost)` before sending bytes.

## Translation, request fitting, and `X-Harness-Losses`

Same-wire hops avoid dialect conversion; cross-wire hops decode into `internal/proxy/msg` and re-encode into the target
hop's wire. Before sending, per-dialect fitting adapts the payload to the target model's verified capabilities:

- **`thinking`:** `FitThinking` reconciles `thinking.type`, `thinking.budget_tokens`, and `output_config.effort` with
  the model's `ThinkingMode` (for example dropping `budget_tokens` when a model accepts adaptive effort only, clamping
  `minimal`/`xhigh` effort, or omitting unsupported reasoning signatures on chat wires).
- **`max_output`:** `CapTokens` clamps `max_tokens` or `max_output_tokens` down to the catalog/listed `max_output`
  ceiling so oversized client defaults do not trigger upstream `400` errors.
- **`schema_drop`:** `DropSchemaKeywords` removes JSON Schema keywords unsupported by the destination wire or model
  family from tool parameter schemas.
- **`content_parts`:** structured `tool_result.content` arrays, unsigned replay `thinking` blocks, `cache_control`
  breakpoints, or non-function hosted tools degrade or drop when the target wire has no lossless equivalent.

When any field is dropped or degraded on the answering try, the proxy emits up to 16 `<kind>:<path>` entries on the
`X-Harness-Losses` HTTP response header:

```text
X-Harness-Losses: degraded:max_output_tokens, dropped:thinking.budget_tokens, dropped:cache_control
```

Check `X-Harness-Losses` and ledger `cache_read` / `cache_write` token counts before comparing prompt-cache hit rates
or reasoning depth across native and translated wires.

## Inspecting routes and verified inventory

```bash
claude-code gateway resolve claude --pool databricks -p dev --model <plain-id> --format json
claude-code gateway resolve gemini --pool ai-gateway -p dev --model <plain-id> --format json
claude-code gateway models --discover --group all --mode subset
claude-code gateway models -p dev --format json
```

- `pick` scores `AuthM2M` ahead of `AuthOAuth` on the same workspace and `SurfaceServing` ahead of `SurfaceGateway`
  when both surfaces are admitted (`--pool databricks` or `--pool auto`).
- `--provider ai-gateway` and `--pool ai-gateway` restrict selection to `provider=databricks` + `surface=gateway`.
- `gateway models` pairs listed limits (`state/providers/served-cache.json`) with catalog limits; `gateway models
  --discover` probes live inference per `(Profile, Auth, Group)` cell and persists verified wires in
  `state/providers/reach.db`.
