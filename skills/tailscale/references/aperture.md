# Aperture by Tailscale

Aperture is an AI gateway that sits between LLM clients (coding agents, apps, scripts) and upstream providers
(OpenAI, Anthropic, Google, Bedrock, Vertex, OpenRouter and others). One place holds the API keys, access rules,
spending limits, telemetry and audit trail.

> Beta, and the docs change often. The snippets here only orient you. For provider settings, environment variables,
> config keys, supported features or model names, fetch the matching page below and do not answer from memory.

## Model (stable)

1. **Identity**: a connection is identified by its Tailscale identity (user email or device tag), so there are no
   per-user API keys.
2. **Routing**: a client names a model; Aperture finds the provider, injects the upstream credential and forwards.
3. **Telemetry**: request and response, token counts, duration, tool use and session are captured asynchronously.
4. **Sessions**: related requests are grouped; client session ids (Claude Code, Codex) are detected automatically.

Everything is denied unless a grant matches.

## Shapes to verify against the live docs

**A grant** can live in the Aperture configuration or in the tailnet policy file, both with the capability
`tailscale.com/cap/aperture`. The one difference is `dst`: configuration grants omit it (the destination is the
Aperture instance); policy-file grants require it, naming the Aperture device (for example `["tag:aperture"]`).

```json
{
  "grants": [{
    "src": ["group:engineering"],
    "app": { "tailscale.com/cap/aperture": [{ "role": "user" }, { "models": "anthropic/**" }] }
  }]
}
```

- `role` and `models` are separate objects in the capability array.
- `models` is one glob string, not an array (`**`, `anthropic/**`, `*/some-model*`); add another `{"models": "..."}`
  entry per pattern.
- `role` (`user` or `admin`) is required: without it requests get HTTP 403 even when `models` matches.
- A `connectors` entry (an array of fully qualified name globs) grants MCP tools and HTTP connector proxies.
- `group:` sources need visible groups enabled for the Aperture device.

**A spending quota** is a token bucket: `capacity` is the cap and `rate` refills it.

```json
{ "quotas": { "daily:<user>": { "capacity": "$10.00", "rate": "$5.00/day", "on_exceed": "reject" } } }
```

`<user>` expands to the Tailscale login (one bucket per person), `<node>` to the node id (one per device).
`on_exceed: "reject"` answers HTTP 429.

**A provider** (Anthropic shown; others differ in `authorization` and `compatibility`):

```json
{
  "providers": {
    "anthropic": {
      "baseurl": "https://api.anthropic.com",
      "apikey": "<upstream key>",
      "models": ["<model id>", "<model id>"],
      "authorization": "x-api-key",
      "compatibility": {"anthropic_messages": true}
    }
  }
}
```

The upstream key sits in Aperture's configuration, not in clients. Do not paste a real key into a prompt or a file in
a repository.

## First request

```bash
open https://aperture.tailscale.com   # create an instance
open http://ai/ui/                    # dashboard, from a tailnet device
curl -s http://ai/v1/messages -H "Content-Type: application/json" \
  -d '{"model":"<model id>","max_tokens":25,"messages":[{"role":"user","content":"hello"}]}'
```

`ai` is the instance's MagicDNS name; if it does not resolve, MagicDNS is off. Use `http://`, not `https://`.

## Current information

Base `https://tailscale.com/docs/aperture/`; append:

- Concepts: `what-is-aperture`, `how-aperture-works`, `get-started`, `configuration` (JSON schema)
- Providers: `set-up-providers`, `provider-compatibility`, and `how-to/use-` plus `anthropic`, `openai`,
  `amazon-bedrock`, `vertex-ai`, `vertex-ai-express`, `google-gemini`, `microsoft-foundry`, `openrouter`, `vercel`,
  `openai-compatible-tools`, `self-hosted`
- Coding agents: `use-your-tools`, `how-to/use-claude-code`, `how-to/use-claude-code-action`, `how-to/use-codex`,
  `how-to/use-opencode`, `cli` (agents, bridges, Gemini CLI, Copilot, Claude Cowork)
- Devices outside the tailnet: `connect-outside-tailnet`
- Access: `control-access`, `reference/aperture-vs-tailnet-grants`, `how-to/grant-model-access`,
  `how-to/set-up-admin-access`, `visible-groups`
- Spending: `manage-spending`, `how-to/set-per-user-spending-limits`, `how-to/set-team-budget`,
  `how-to/check-and-refill-budgets`
- Guardrails: `guardrails`, `how-to/set-up-guardrails`
- Integrations: `integrate`, `how-to/build-custom-webhook`, `integrate/oso`, `integrate/cerbos`, `integrate/cribl`,
  `integrate/highflame`
- Observability: `observe-and-export`, `how-to/export-usage-data-to-s3`
- MCP and connectors: `mcp-server`, `how-to/grant-mcp-tool-access`, `connectors`, `connectors/get-started`,
  `connectors/reference`, `connectors/use-a-connector`, `connectors/set-up-authenticated-mcp-connector`,
  `how-to/set-up-http-api-connector`, `how-to/set-up-per-user-oauth2-connector`
- Chat: `how-to/set-up-chat-ui` (`chat_models`, `enable_chat_ui`), `chat-sandbox`, `how-to/enable-sandbox`,
  `how-to/manage-sandbox`
- Dashboards and indexes: `reference/dashboard`, `reference/dashboard-admin`, `reference`, `how-to`,
  `troubleshooting`; anything else starts at `https://tailscale.com/docs/aperture`
- Use cases: `https://tailscale.com/docs/use-cases/ai-infrastructure-access/centralize-llm-access-and-spending`
  (central keys, cost per person) and
  `https://tailscale.com/docs/solutions/route-ai-code-reviews-through-aperture`

## Answering pattern

Match the question to a page (or the index), fetch it, and quote config keys, environment variables, model names and
prices exactly. If a value is not on the fetched page, say so rather than invent it.
