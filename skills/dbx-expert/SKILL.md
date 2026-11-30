---
name: dbx-expert
description: >-
  Databricks proxy model routing and diagnosis (401/403/404/429/503, wires, profiles, tokens, cost), CLI/Python
  SDK (jobs, clusters, tables, bundles, SQL, Unity Catalog) and cluster SSH. Use for any Databricks, profile,
  workspace, job or table task.
---

# Databricks (dbx-expert)

How an agent's model call reaches a Databricks workspace here, and what to run when it fails. Commands and gotchas
live in `rules/harness/credentials-proxy.md` (Databricks routes, service-principal identity); this is the task-first
how-to.

| Need | Read |
| --- | --- |
| A model call failed (symptom to fix) | [references/errors.md](references/errors.md) |
| Wires, endpoints and limits | [references/wires.md](references/wires.md) |
| A workload on a cluster (warm, SSH tunnel, ship, run, fetch) | [references/remote-compute.md](references/remote-compute.md) |
| The databricks CLI: sign in, profiles, commands, querying data | [references/cli.md](references/cli.md) |
| Python SDK code, with runnable examples | [references/sdk.md](references/sdk.md) |
| Runnable SDK example: auth, profiles | `references/examples/1-authentication.py` |
| Runnable SDK example: clusters, jobs | `references/examples/2-clusters-and-jobs.py` |
| Runnable SDK example: SQL, warehouses | `references/examples/3-sql-and-warehouses.py` |
| Runnable SDK example: Unity Catalog | `references/examples/4-unity-catalog.py` |
| Runnable SDK example: serving, vector search | `references/examples/5-serving-and-vector-search.py` |
| This machine's real hosts, cluster ids and SSH aliases (gitignored; may be absent) | `references/local/hosts.md` |
| Anything else | <https://docs.databricks.com/llms.txt> (fetch the index, then the page) |

## The shape

```text
agent (claude|codex|copilot|gemini|opencode|pi)
  -> loopback proxy http://127.0.0.1:18765/p/<profile>/...   (token never printed)
    -> <workspace-host>/serving-endpoints/...               (dev, qa or prod workspace)
```

- Three workspaces are three profiles: `dev`, `qa`, `prod`. Agents call only the proxy, never the workspace.
- Credentials sit only in the encrypted vault or a provider's `auth.command`, never in a file or a log line.
- Every agent shares one proxy, the `shared` team on the daemon (`claude-code doctor` shows `teams: 1 teams`).
  More teams are data: `claude-code vault set overlay proxy-teams --file <f>` checks the document (`reserved` ≤ 16)
  and `vault rm overlay proxy-teams --yes` goes back.

## Which profile runs

A concrete `--profile <p>` or overlay `profile` selects that profile; `--model auto` rotates models only, not the
route. To request the Databricks workspace pool for an ask, pass
`--overlay '{"provider":"databricks","profile":"auto"}'`.
Full precedence and fallback behavior: `rules/harness/providers.md` → Routing precedence.

Print the decision without running anything: `claude-code gateway resolve <agent> --model <m> [--profile <p>]`.
A model the fresh listing lacks prints `served: no` with the served alternatives.

## Who signs in

- Identity follows `--as`, then `claude-code databricks identity --profile <p> auto|user|sp`. Headless `auto` prefers
  a paired service principal and falls back to the user login with a note; `databricks login` mints an SP or runs user
  login per that setting (`rules/harness/credentials-proxy.md` → Databricks service-principal identity).
- Doctor's credential rows end with `source=vault`, `source=env <NAME>` or `source=command`. An env var that
  shadows the vault entry is flagged `(shadows the vault entry)`: unset it or accept it.
- Sign in: `claude-code databricks login --profile <p>`. Smoke test: `claude-code databricks check --all`.
- Tokens refresh early (half their life, at most 20 minutes) and the proxy refreshes behind the request. It loads new
  token code only on `claude-code gateway proxy --restart`.
- One service-principal mint per token lifetime, across processes; each mint writes an `sp_mint` row to
  `state/harness/audit.jsonl`.

## Tokens to the proxy

- A session token is scoped to one profile's `/p/<profile>/` routes: `claude-code resolve --proxy`
  (`--refresh` mints a new one). Agents get theirs at launch. It is handed out only when the caller's
  `ANTHROPIC_BASE_URL` is the loopback proxy; any other base gets exit 1 and the host named, never the token.
- An editor needs a named client token: `claude-code gateway proxy --secret --client-token <name>` prints it once;
  `--revoke-client-token <name>` deletes it. It reaches only `/p/<profile>/` serving routes.

## Add or check a model

```bash
claude-code models discover --profile dev            # preview what the listing adds
claude-code models discover --profile dev --apply --verify   # save, drop ids answered "deprecated", flag broken ones
claude-code models discover --profile dev --drop <id> --apply   # remove an id and stop re-adding it
claude-code models discover --undrop <id> --apply    # let discovery add it again
claude-code gateway resolve <agent> --model <id> --profile dev   # does it route, and on which wire
```

- A listing is not proof the model answers. `--verify` and `claude-code databricks check` send one tiny streamed
  request. Verdicts: ok, deprecated, broken (accepted, but the stream ended without its terminator, had no content or
  carried an error frame) or an error class. Only "deprecated" is dropped under `--apply`; a broken model is
  reported with the `--drop <id> --apply` command to run by hand.
- The proxy also drops a model by itself when real traffic gets "This endpoint <id> is deprecated" (no extra call;
  the auto pool honours it). Lift it with `--undrop <id> --apply`.
  Still finish with a real call:
  `claude-code agents ask --overlay '{"agent":"<a>","provider":"databricks","profile":"dev","model":"<id>"}'
  -- "say pong"`.

## Prompt caching

- The 1-hour cache is requested with `"cache_control": {"type": "ephemeral", "ttl": "1h"}` and no beta header.
  Databricks answers 400 to the beta header; the proxy already strips `advanced-tool-use-2025-11-20` on Databricks.
- Cache read and write counts are recorded per response (`cache_read_input_tokens`,
  `cache_creation_input_tokens`, and the 1-hour part). See them with `claude-code usage --days 7`.

## Cost

- Tokens: `claude-code usage --days 7`. Dollars: set prices once per profile (USD per million tokens), then
  `claude-code usage --cost`:

  ```bash
  claude-code configure provider dev options.warehouse_id=<id> \
    'options.prices={"<model-id>":{"input":0,"output":0,"cache_read":0,"cache_write":0}}'
  ```

- `vault ls providers dev` shows them; an empty `warehouse_id=` or `options.prices={}` clears.
- The figure is labelled `est.`: local ledger tokens times your price table, not an invoice. With no prices set,
  `usage --cost` prints one hint line.
- A billed report from `system.billing` is not available yet: it needs `USE SCHEMA` and `SELECT` on `system.billing`
  and `system.serving` for the identity that runs the query. The three workspaces share one metastore.

## Gotchas

- Model traffic uses serving-endpoints routes only; the rule:
  `rules/harness/credentials-proxy.md` → Databricks routes (key rule).
- Never call a workspace directly from an agent or with `curl`; probe with `agents ask` and read metadata with
  `claude-code databricks api <path> --profile <p>`, whose serving-endpoints output lists creator addresses — keep
  it on the machine.
- Never print, paste or store a token, nor put a secret in a file, brief, commit or log; the rule:
  `rules/harness/credentials-proxy.md` → Credentials.
- Credential verbs print `<redacted: N bytes>` unless `--secret`; only the main session may run it.
- Never hand-edit generated agent menus (Codex, OpenCode, Copilot catalogs; Pi `models.json`); change their source,
  then run `claude-code configure restore --agent <a>` (or `all`). `settings.json` is owner-maintained, not generated
  (`rules/harness/settings-management.md`); unscoped `configure restore` resets settings to the template.
- Codex and Pi rebuild their menus at launch from the cached listing; refresh a stale one with `claude-code doctor
  --refresh` or `claude-code models preflight --live`.
- A process killed mid-token-refresh can lose a user login, so renew it with `databricks login --profile <p>`.
- Production is read-only from a session; deploys go through its pipeline.
