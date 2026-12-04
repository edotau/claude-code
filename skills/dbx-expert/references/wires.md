# Databricks wires and limits

Each model rides one wire. The harness picks it from the cached workspace listing, not from a call.
Listing: `GET /api/2.0/serving-endpoints` (one endpoint: `/<name>`). Per endpoint it keeps `id`, `task`, `ready`,
`api_types`, `model_class`, `context` and `output` (`~/.claude/internal/routing/served/cache.go`).

| Wire | Proxy path under `http://127.0.0.1:18765/p/<profile>/` | Upstream under `<workspace-host>/serving-endpoints` | Models | Decided by |
| --- | --- | --- | --- | --- |
| anthropic | `v1/messages` (the root) | `/anthropic/v1/messages` | Claude | Claude family and an anthropic route |
| responses | `responses/...` | `/responses` | Listed Responses models | Both API types below |
| openai (chat) | `openai/...` | `/chat/completions` | open-weights, Grok, GPT with no Responses | the fallback when neither above applies |
| gemini | `gemini/...` | `/gemini` | Gemini | agy only, native Gemini ids |

- Listed Responses requires both `openai/v1/responses` and `codex/v1/responses` in `api_types` (`ListedResponses`).
- Without `api_types` the rule falls back to the family: GPT that is not chat-only counts as Responses
  (`ResponsesServable`, `~/.claude/internal/routing/providers/resolve.go`). Codex also refuses Grok.
- Pi sends Grok to chat: Databricks does not stream it on Responses.

## Who speaks what to the proxy

- claude: anthropic wire (`/v1/messages`). A Responses-only model is refused (no translation).
- codex: responses only (`wire_api = "responses"`).
- copilot: BYOK to the proxy; the Responses wire (`wire_api`) only when the model's wire is Responses.
- gemini (agy): `gemini/` for Gemini ids; every other family goes to `openai/`; Responses-only is refused.
  agy takes one wire per process (`AGY_LLM_GATEWAY_WIRE_PROTOCOL`), so a non-Gemini launch (openai wire) lists only
  that id; Gemini ids over `openai/` fail (spike 2026-12-03, `databricks-gemini-4-argon`: 400 INVALID_ARGUMENT,
  unknown `reasoning_effort` in `generation_config`), so no mixed menu. A Gemini launch lists the served Gemini ids.
  `gemini models|catalog --profile <name|all>` prints typed rows (wire, auth, also_on, refusals); a typed id runs as
  typed (R8).
- opencode: its menu splits Responses, native Claude and chat; each entry gets its own base.
- pi: three providers, `dbx-claude` (anthropic), `dbx-gpt` (responses), `dbx-chat` (openai).

## Limits

- `LimitsFor` prefers catalog context, else listed context; fresh listed output beats catalog output.
  The listing's numbers are parsed from the endpoint description (`internal/routing/providers/resolve.go`).
- Pi always writes `contextWindow` via `ContextTokens` (listed context, catalog, family/row caps; unknown non-Claude:
  128,000). It writes known output as `maxTokens`; unknown chat output gets 8192, other unknown output is omitted
  (`internal/driver/pi/config.go`).
- Nothing known: Codex assumes 128,000 (`models.ContextWindowUnknown`) and warns; OpenCode writes no `limit`
  block (it needs both numbers); Copilot uses the catalog window with its own output cap, not the listing.
- No verb prints them. `claude-code models --live --profile <p>` lists what a profile serves; read the numbers in
  `~/.claude/state/harness/preflight/served-<profile>.json` (refresh: `claude-code doctor --refresh`).

## Known gotchas

- GPT models on the chat wire reject `store` (HTTP 400); Pi sets `supportsStore: false` on `dbx-chat`.
- The 1-hour prompt cache is `ttl: "1h"` in `cache_control`, with no beta header.
  The proxy strips `advanced-tool-use-2025-11-20`; Databricks rejects some beta flags.

## Print one wire decision

`claude-code gateway resolve <agent> --model <id> --profile <p>` prints the overlay and wire id and sends nothing.
`--format json` for scripts; exit 2 means the agent cannot run that model.
