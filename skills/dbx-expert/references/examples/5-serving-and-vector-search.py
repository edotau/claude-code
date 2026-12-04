"""List model-serving readiness separately from querying a vector index."""

from databricks.sdk import WorkspaceClient

workspace = WorkspaceClient(profile="<profile>")
endpoints = [
    (endpoint.name, endpoint.state.ready if endpoint.state else None)
    for endpoint in workspace.serving_endpoints.list()
]
response = workspace.vector_search_indexes.query_index(
    index_name="<catalog>.<schema>.<index>",
    columns=["<id column>", "<text column>"],
    query_text="<search text>",
    num_results=5,
)
rows = response.result.data_array if response.result else []
# Neither operation runs a model request through the harness proxy.
