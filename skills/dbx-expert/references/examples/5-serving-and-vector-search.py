"""Model serving and vector search: https://databricks-sdk-py.readthedocs.io/en/latest/workspace/serving/index.html"""

from databricks.sdk import WorkspaceClient

w = WorkspaceClient(profile="dev")

# Serving endpoints: list only; agent model probes use `claude-code agents dispatch`, never `serving_endpoints.query`.
for ep in w.serving_endpoints.list():
    print(ep.name, ep.state.ready if ep.state else None)

# Vector search: query an index by text and print the hits.
hits = w.vector_search_indexes.query_index(
    index_name="main.default.docs_index",
    columns=["id", "text"],
    query_text="refund policy",
    num_results=5,
)
for row in hits.result.data_array:
    print(row)
