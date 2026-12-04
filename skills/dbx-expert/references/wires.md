# Databricks wires and limits

Compare three things separately: the client's wire, the route plan's wire, and the endpoint URL assembled upstream.
`claude-code gateway resolve` previews a route and `claude-code gateway proxy --status` reports the daemon;
the paths below describe the daemon's implementation.

## Paths

The daemon accepts these client paths, optionally prefixed by `/d/<dispatch>`:

| Wire | Client path | Suffix appended by the upstream caller |
| --- | --- | --- |
| Anthropic | `/v1/messages` | `/v1/messages` |
| OpenAI chat | `/v1/chat/completions` | `/chat/completions` |
| Responses | `/v1/responses` | `/responses` |
| Gemini | `/v1beta/models/<model>:generateContent` | `/models/<model>:generateContent` |
| Gemini streaming | `/v1beta/models/<model>:streamGenerateContent` | `/models/<model>:streamGenerateContent?alt=sse` |

`internal/proxy/upstream/caller.go:Endpoint` takes the hop endpoint, then profile base URL, then provider base URL.
It appends the wire suffix; it does not automatically add a Databricks serving prefix. Compare the configured base
with the desired `<workspace host>` serving API. OpenAI-style bases already carry their version/path prefix.
A profile's workspace host can substitute a `{host}` placeholder; it does not repair an otherwise missing base.

The caller also knows `/<model>/invocations`, but the default conversational codec registry has no invocations
codec and the daemon has no corresponding client endpoint. The old `/p/<profile>/` client path is not recognized.

## What the listing says

The serving fetcher reads `/api/2.0/serving-endpoints`, follows pagination and excludes embedding tasks.
It marks only a `READY` state as ready, rather than assuming an empty state is usable. Its current wire inference is:

- Claude family in the endpoint name → Anthropic.
- A task containing `responses` → Responses.
- Other known model families or an `llm/` task → OpenAI chat.
- Anything else → invocations.

This implementation does not read `api_types`, context limits or output limits from endpoint descriptions.
In particular, it does not automatically label a Gemini-named endpoint as native Gemini wire.

The served cache records fetched time, TTL, model rows and workspace host in `state/providers/served-cache.json`.
Its default TTL is 24 hours. The gateway currently reads found entries without checking freshness, builds cells
with the provider's wire rather than the listed wire, and leaves served-readiness enforcement unset.
Consequently a preview can be stale or unproven; compare its actual output rather than inferring the wire from a name.

## Who speaks what

The agent id, runner and wire are separate route coordinates. Do not select a wire solely from the agent name.
The proxy has codecs for Anthropic, OpenAI chat, Responses and Gemini. Different-wire traffic passes through the
neutral message representation in `internal/proxy/msg`; same-wire requests avoid that conversion.
Translation can carry tool calls and reasoning while still losing unsupported features. The walker records those
losses and individual tries with usage. It cannot change upstreams after response bytes have been written.

## Limits and caching

Treat a model's context window and maximum output as separate limits. The listing parser does not populate them;
look for known values in the model catalog and route result rather than treating an absent number as unlimited.
A context error calls for a smaller prompt or a model with a known larger window, not a credential rotation.

Cache reads and cache creation are separate usage counts. Some encoders report cache-control or reasoning losses;
Responses/Gemini usage conversion can fold cache creation into input. Review reported losses before comparing a
translated run's caching behavior to a native one.

The upstream caller forwards `anthropic-beta` as supplied. The old harness's beta-filter and chat-field-rewrite
claims are not a basis for this build. For a rejected `store`, beta or generation field, inspect the endpoint's
accepted wire and payload. Same-wire forwarding does not itself fix an invalid request field.

## Print one decision

```bash
claude-code gateway resolve <agent> --provider databricks --profile <profile> --model <model> --format json
```

Read `hops`, route wire/runner, `skipped` and `reason`. This is a local plan, not an inference probe.
