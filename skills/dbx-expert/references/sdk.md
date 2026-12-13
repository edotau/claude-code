# Databricks Python SDK (`databricks-sdk`)

Use `databricks-sdk` for multi-step workspace automation, typed pagination, or code deployed inside jobs and apps. For
one-off inspections, `bin/databricks` in [cli](cli.md) requires no Python script. Keep workspace hostnames, tokens, and
customer rows out of source files and logs.

## Ephemeral `uv run` with in-memory vault credentials

Run local SDK scripts through `claude-code databricks env -p <profile> --exec -- uv run ...` (`<profile>` = `dev`,
`qa`, or `prod`):

```bash
claude-code databricks env -p dev --exec -- uv run --with databricks-sdk python -c '
from databricks.sdk import WorkspaceClient

w = WorkspaceClient()
me = w.current_user.me()
print("authenticated:", bool(me.id), "active:", me.active)
'
```

- **Zero plaintext `.databrickscfg` secrets:** `databricks env` mints `DATABRICKS_HOST` and `DATABRICKS_TOKEN` from
  `state/vault-v1.db` (`m2m` priority 0 -> `oauth` priority 1, or pinned with `--auth m2m|oauth`), scrubs conflicting
  `DATABRICKS_CONFIG_PROFILE`, `DATABRICKS_CLIENT_ID`, `DATABRICKS_CLIENT_SECRET`, and `DATABRICKS_AUTH_TYPE` env vars,
  and execs `uv`.
- **Unified Auth compatibility:** no-arg `WorkspaceClient()` picks up the in-memory `DATABRICKS_HOST` +
  `DATABRICKS_TOKEN` pair directly without writing `state/databricks/` files or touching `~/.databrickscfg` secrets, and
  the same `WorkspaceClient()` call works unchanged inside Databricks serverless/cluster runtimes.

## Standalone template scripts

The `examples/` directory holds focused SDK templates (replace `<profile>` and object placeholders before running, or
omit `profile=` when launching under `claude-code databricks env -p <profile> --exec --`):

| Topic | Template | Workspace effect |
| --- | --- | --- |
| Workspace and account clients | [Python](examples/1-authentication.py) | Reads caller identity and account workspaces |
| Clusters and notebook jobs | [Python](examples/2-clusters-and-jobs.py) | Creates compute/job, runs task, terminates cluster |
| SQL warehouses and parameters | [Python](examples/3-sql-and-warehouses.py) | Starts warehouse, executes parameterized SQL |
| Unity Catalog and Volumes | [Python](examples/4-unity-catalog.py) | Lists metadata, creates schema/volume, uploads file |
| Serving and Vector Search | [Python](examples/5-serving-and-vector-search.py) | Lists endpoint states, queries vector index |

## Serving Endpoints and OpenAI client against `/serving-endpoints` or `/ai-gateway`

Inspect endpoint readiness and rollout status with `WorkspaceClient`, or point the standard `openai` Python SDK at
either Databricks surface using the in-memory `DATABRICKS_HOST` and `DATABRICKS_TOKEN` environment variables:

```python
import os
from databricks.sdk import WorkspaceClient
from openai import OpenAI

w = WorkspaceClient()
ep = w.serving_endpoints.get("<endpoint-name>")
ready = ep.state.ready if ep.state else None
rollout = ep.state.config_update if ep.state else None

host = os.environ["DATABRICKS_HOST"].rstrip("/")
token = os.environ["DATABRICKS_TOKEN"]

# Surface 1: Serving Endpoints (databricks-<id>)
serving_client = OpenAI(api_key=token, base_url=f"{host}/serving-endpoints")
chat = serving_client.chat.completions.create(
    model="databricks-<model>",
    messages=[{"role": "user", "content": "Reply with OK."}],
    max_tokens=16,
)

# Surface 2: Unity AI Gateway Open Responses (/ai-gateway/mlflow/v1 -> system.ai.<id>)
gateway_client = OpenAI(api_key=token, base_url=f"{host}/ai-gateway/mlflow/v1")
resp = gateway_client.responses.create(
    model="system.ai.<model>",
    input="Reply with OK.",
    max_output_tokens=16,
)
```

Run with `claude-code databricks env -p dev --exec -- uv run --with databricks-sdk --with openai python <script.py>`.
Direct SDK inference bypasses the harness loopback proxy (`127.0.0.1:18765`), so it tests upstream reachability rather
than harness route plans or usage ledger recording.

## SQL Statement Execution API

Bind literal values with `StatementParameterListItem`; build catalog, schema, and table identifiers from validated
constants rather than string-interpolating untrusted input:

```python
import time
from databricks.sdk import WorkspaceClient
from databricks.sdk.service.sql import StatementParameterListItem, StatementState

w = WorkspaceClient()
res = w.statement_execution.execute_statement(
    warehouse_id="<warehouse-id>",
    statement="SELECT id, status FROM <catalog>.<schema>.<table> WHERE score >= :min_score LIMIT 25",
    parameters=[StatementParameterListItem(name="min_score", value="0.9", type="DOUBLE")],
    wait_timeout="30s",
)
while res.status and res.status.state in (StatementState.PENDING, StatementState.RUNNING):
    time.sleep(2)
    res = w.statement_execution.get_statement(res.statement_id)

if res.status and res.status.state == StatementState.SUCCEEDED:
    cols = [c.name for c in res.manifest.schema.columns]
    rows = [dict(zip(cols, r)) for r in (res.result.data_array or [])]
```

For large result sets (`res.manifest.total_chunk_count > 1`), iterate `w.statement_execution.get_statement_result_chunk_n`
by `chunk_index`.

## Jobs, waiters, and Unity Catalog Volumes

- **Waiters and run states:** `run_now_and_wait` and `.result()` wait for lifecycle termination (`TERMINATED`), not task
  success; always verify `run.state.result_state == RunResultState.SUCCESS`. Fetch multi-task outputs with each task's
  `task.run_id` rather than the parent `run.run_id`.
- **Lazy iterators:** `w.jobs.list()`, `w.clusters.list()`, `w.tables.list(...)`, and `w.volumes.list(...)` stream pages
  lazily; iterate directly or wrap bounded queries in `list(...)`.
- **Volumes and Vector Search:** stream binary artifacts to `/Volumes/<catalog>/<schema>/<volume>/<path>` with
  `w.files.upload(path, binary_stream, overwrite=True)` and query vector indexes via
  `w.vector_search_indexes.query_index(index_name="<catalog>.<schema>.<index>", columns=["id", "text"], query_text="...",
  num_results=5)`.

## Reference documentation

- Python SDK docs: <https://databricks-sdk-py.readthedocs.io/en/latest/>
- Workspace REST API: <https://docs.databricks.com/api/workspace/introduction>
- LLM index for current Databricks surfaces: <https://docs.databricks.com/llms.txt>
