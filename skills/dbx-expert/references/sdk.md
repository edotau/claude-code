# Databricks Python SDK

Use the `databricks-sdk` Python package for repeated workspace operations or code running inside a job. For a single
inspection, the vendor commands in [cli](cli.md) need less scaffolding. SDK calls use vendor authentication; they do
not read the harness vault or exercise the harness model router.

## Authentication

Construct `WorkspaceClient(profile="<profile>")` for a named vendor profile. A no-argument client uses unified auth,
including configured environment credentials and supported notebook/runtime credentials. `AccountClient` is a
separate client for account-level operations, using an account-level profile. Keep credential values out of code.

These examples are templates: replace placeholders before execution. They contact a workspace/account; several
create resources or start compute. The authentication example keeps identity results in variables, not in logs.

| Topic | Example | Effects |
| --- | --- | --- |
| Workspace/account auth | [Python](examples/1-authentication.py) | Reads identity/workspaces |
| Clusters and notebook jobs | [Python](examples/2-clusters-and-jobs.py) | Creates compute/job, runs it |
| Warehouses and SQL | [Python](examples/3-sql-and-warehouses.py) | Starts compute, submits SQL |
| Unity Catalog and volumes | [Python](examples/4-unity-catalog.py) | Reads metadata, creates/uploads |
| Serving and vector search | [Python](examples/5-serving-and-vector-search.py) | Lists/queries |

## Long operations and collections

Many lifecycle methods return a waiter: call `.result()` to obtain the completed resource, or use the corresponding
`*_and_wait` method. Completion of a run is not synonymous with a successful task result; inspect its result state.
Listing methods are lazy iterators. Iterate or materialize them rather than indexing the iterator itself.

For notebook tasks in a multi-task run, fetch output by the task's run id, not the parent job id. Cluster `delete`
terminates compute; permanent deletion is a different operation. A created job definition remains after a run ends.

## SQL and data

Use statement parameters for values, with explicit parameter types where useful. Parameters do not replace catalog,
schema or table identifiers: construct those identifiers from known names and quote each component as needed.
A statement can still be pending when the request returns. Read its status, then retrieve the statement by id to
follow completion; process subsequent result chunks for large results. The example uses a small bounded query.

Unity Catalog names have three components for tables and volumes. Files in a volume use
`/Volumes/<catalog>/<schema>/<volume>/...`; this is shared storage, unlike the driver's ephemeral local disk.
Creating schemas/volumes and uploading files changes workspace state; metadata listing does not.

## Serving and vector search

Listing endpoint metadata and querying a vector index are different operations from model generation. The example
keeps those separate. The model router is evaluated through its own route/dispatch path, not through an SDK serving
client; this build's CLI currently offers only the route preview. A successful SDK call cannot prove that path works.

## Look up API details

- SDK reference: <https://databricks-sdk-py.readthedocs.io/en/latest/>
- Workspace REST reference: <https://docs.databricks.com/api/workspace/introduction>

Use the installed SDK version's signature when a method or response shape differs. Record that version with a
reproduction rather than silently switching between a method returning a waiter and one returning a response.
