"""Start a selected warehouse and submit a small parameterized SQL query."""

from databricks.sdk import WorkspaceClient
from databricks.sdk.service.sql import StatementParameterListItem, StatementState

workspace = WorkspaceClient(profile="<profile>")
warehouses = list(workspace.warehouses.list())
warehouse_id = "<warehouse-id>"
workspace.warehouses.start(id=warehouse_id).result()
response = workspace.statement_execution.execute_statement(
    warehouse_id=warehouse_id,
    statement="SELECT * FROM <catalog>.<schema>.<table> WHERE amount > :minimum LIMIT 10",
    parameters=[StatementParameterListItem(name="minimum", value="10", type="DOUBLE")],
    wait_timeout="30s",
)
statement_id = response.statement_id
rows = None
if response.status and response.status.state == StatementState.SUCCEEDED:
    columns = [column.name for column in response.manifest.schema.columns]
    rows = [dict(zip(columns, values)) for values in response.result.data_array or []]
# Other states need inspection; statement_id identifies a pending statement for later retrieval.
