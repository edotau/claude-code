"""Read workspace identity and account workspaces with separate vendor profiles."""

from databricks.sdk import AccountClient, WorkspaceClient

workspace = WorkspaceClient(profile="<profile>")
identity = workspace.current_user.me()

# Unified auth can also select credentials from the environment or supported runtime.
runtime_client = WorkspaceClient()

account = AccountClient(profile="<account profile>")
workspaces = list(account.workspaces.list())
# Identity and workspace details remain local variables, not diagnostic log output.
