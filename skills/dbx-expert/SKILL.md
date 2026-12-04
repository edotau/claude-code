---
name: dbx-expert
description: >-
  Databricks proxy model routing and diagnosis: 401/403/404/429/503, wires, profiles, tokens and cost. Use for any
  Databricks, profile, workspace, job or table task, including CLI/Python SDK jobs, clusters, tables, bundles, SQL,
  Unity Catalog and cluster SSH.
schema: 1
metadata:
  scope: harness
  paths:
    - "internal/ops/databricks/**"
    - "internal/ops/usage/**"
    - "internal/provider/**"
    - "internal/proxy/**"
    - "internal/observe/**"
  version: "1.0.0"
---

# Databricks (dbx-expert)

Resolve the model route separately from workspace authentication, then diagnose the failing layer. For workspace
work, use the vendor CLI or SDK. An agent is a vendor CLI; `pi` is a runner, not an agent. A profile is an account,
a provider is an endpoint platform, and a model is a plain id.

| Task | Reference |
| --- | --- |
| Diagnose HTTP errors or an incomplete stream | [errors](references/errors.md) |
| Compare wire paths, model metadata and translation | [wires](references/wires.md) |
| Sign in with the vendor CLI, inspect jobs or tables, deploy bundles, run SQL | [cli](references/cli.md) |
| Write Python for auth, clusters/jobs, SQL, Unity Catalog, serving or vector search | [sdk](references/sdk.md) |
| Run a CPU workload through a cluster SSH connection | [remote-compute](references/remote-compute.md) |

## The shape

The implementation separates routing (`internal/provider/routing`), credentials (`internal/provider/auth`),
serving inventory (`internal/provider/inventory`) and request forwarding (`internal/proxy`). The intended request
path is agent → loopback proxy → configured upstream base plus wire path. The proxy uses `/v1/...` paths, optionally
under `/d/<dispatch>`; the old `/p/<profile>/` shape is not supported here.

Check the actual command surface with `claude-code -h`. This binary exposes gateway previews and vault operations,
but `internal/cli/root.go:DefaultApp` does not register Databricks or usage handlers and gives the gateway a nil
proxy controller. Source packages are not proof of a runnable login, model dispatch or cost report.

## Which profile runs

```bash
claude-code gateway resolve <agent> --provider databricks --profile <profile> --model <model> --format json
```

This produces a route plan without contacting a workspace. Inspect `hops`, wire/runner, `skipped`, and `reason`.
Exit 1 means a planning error or no hops; exit 2 is command usage. Use a plain model id, not a profile-prefixed string.
`--fallback none` makes the single-route intent explicit; the other supported modes are `pin`, `agents` and `all`.

The gateway reads registry defaults and the `providers` vault overlay, not the dynamic `~/.databrickscfg` merge.
A vendor CLI profile need not appear in the gateway. Unknown login health and catalog models can enter a preview
without a live serving listing: a resolved route is not proof of a working credential or successful inference.

## Who signs in

The Databricks ops package merges registry profiles and INI sections. A registry profile's `options.cli_profile`
selects its section; otherwise its id is used. `ResolveProfile` requires an explicit profile when several exist.
Keep actual hosts, file contents and tokens out of reports; use `<profile>` and `<workspace host>` placeholders.

- Service-principal acquisition uses registry/vault inputs, with INI fallback. The cache binds the token to host,
  client id and credential, with a one-minute expiry skew.
- Static key/PAT acquisition checks environment, vault, then the provider's auth command. Source precedence differs
  by auth kind; a valid user login does not establish that the SP credential is valid.
- `internal/ops/databricks/login.go:Login` uses user OAuth PKCE for OAuth profiles or `User=true`; otherwise it
  verifies the configured credential. Its OAuth token cache persists through the vault.
- The harness login handler is not reachable in this binary. Vendor login is a separate working flow documented
  in [cli](references/cli.md); it updates the vendor profile, not the harness vault.

Inspect stored names rather than credential values:

```bash
claude-code vault ls secrets
claude-code vault ls overlay
```

Credentials, environment entries and overlays are separate vault buckets. A `providers` overlay describes routes;
it is not itself a login. Stored credentials belong in the vault, not in command examples or tracked configuration.

## Tokens to the proxy

The proxy's session credential is distinct from an upstream Databricks credential. `internal/proxy/session` tracks
session attribution without storing token values; the daemon validates a client token before calling its planner.
A local 401 for a missing session token is therefore not evidence of an expired workspace login.

There is no runnable session-token minting command or model dispatch in this CLI. Do not treat old token-helper
commands or named-client-token flags as part of this build. The proxy command's help alone is not operational proof.

## Add or check a model

The vendor's serving-endpoint listing is available in [cli](references/cli.md). Use its exact id and workspace when
comparing a gateway preview. A listed endpoint, even one marked ready, has not yet answered an inference request.

`internal/ops/databricks/check.go:CheckProfile` probes SP/user OAuth and lists serving endpoints; it does not send a
tiny streamed inference request. It can return cached models after a failed check, flagged by `cached: true` and a
`*` on the ready count. The listing's default TTL is 24 hours; the gateway currently ignores that freshness flag.

The listing fetcher omits embeddings and marks only `READY` endpoints ready. Gateway cells currently use the
provider's wire rather than each listed model's wire and do not require served readiness.
See [wires](references/wires.md).
The CLI has no model discovery/apply/drop operation. A proxy cooldown on an unserved model is not permanent deletion.

## Prompt caching

Keep cache reads and cache writes distinct from fresh input tokens. Translation can lose cache-control information;
a same-wire request is preferable when preserving native features matters. Compare the recorded translation losses
and usage fields rather than assuming a requested cache policy was honored. See [wires](references/wires.md).

## Cost

`internal/ops/usage` reports indexed usage by day, agent, provider, profile and model. Its sync operation follows the
ledger log and imports vendor sessions through `internal/observe/usageimport`, updating the index and cursors.
Handlers use `state/usage/ledger.jsonl` and `state/usage/ledger.db`; the usage verb is not registered in this CLI.

Distinguish tokens, charged USD and shadow USD. Databricks defaults to API billing; subscription estimates belong
in shadow spend. `internal/observe/price` selects an effective-dated provider/model row, then a wildcard provider.
Rates are integer micro-USD per million tokens, not decimal USD per million. Missing prices yield estimated spend
without a price reference, so zero dollars alone does not establish free usage. Reports are not workspace invoices.

`internal/observe/budget` reports settled calendar totals. Neither a route preview nor a budget declaration measures
spend. Include the period, billing kind, price reference or missing-price status, and billed versus shadow USD.
There is no working usage report or price editor command in this binary.

## Gotchas

- Separate evidence: route resolved; identity acquired; listing fetched; inference completed; usage recorded.
  Report only observed steps, with failure origin, HTTP status, classified reason and evidence age.
- A stream that has started cannot transparently move to a new upstream. Treat partial output as incomplete.
- Workspace metadata can expose identity details. Summarize with placeholders rather than pasting response bodies.
- SDK and vendor CLI authentication do not implicitly import credentials into the harness vault.
- Missing CLI wiring is not a workspace outage. The unavailable verbs are listed below rather than used as remedies.

## Left out (not built yet)

The default CLI omits `databricks profiles/login/check`, `usage` and `usage sync`, `models discover`, `agents dispatch`,
`doctor` and `configure prices`. Proxy lifecycle flags have no controller. These are not runnable recovery steps.
