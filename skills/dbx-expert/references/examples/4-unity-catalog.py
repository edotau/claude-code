"""Inspect catalog metadata, then create a schema/managed volume and upload one file."""

from databricks.sdk import WorkspaceClient
from databricks.sdk.service.catalog import VolumeType

workspace = WorkspaceClient(profile="<profile>")
catalogs = list(workspace.catalogs.list())
schemas = list(workspace.schemas.list(catalog_name="<catalog>"))
tables = list(
    workspace.tables.list_summaries(catalog_name="<catalog>", schema_name_pattern="<schema>")
)
table = workspace.tables.get(full_name="<catalog>.<schema>.<table>")
columns = [(column.name, column.type_name) for column in table.columns or []]

workspace.schemas.create(name="<new schema>", catalog_name="<catalog>")
workspace.volumes.create(
    catalog_name="<catalog>",
    schema_name="<new schema>",
    name="<volume>",
    volume_type=VolumeType.MANAGED,
)
with open("<local file>", "rb") as source:
    workspace.files.upload(
        "/Volumes/<catalog>/<new schema>/<volume>/<file>", source, overwrite=True
    )
