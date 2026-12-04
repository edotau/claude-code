# Databricks vendor CLI

Use `databricks`, not `claude-code databricks`, for the commands below. Replace every angle-bracket placeholder;
quote substituted values when needed. These commands use the vendor's authentication, not the harness vault.
Install the current vendor CLI using its platform instructions: <https://docs.databricks.com/aws/en/dev-tools/cli/>.
Use `databricks -h` and a subcommand's `-h` to check the installed version's available operations.

## Profiles, login and serving metadata

```bash
databricks auth profiles --skip-validate
databricks auth login --host '<workspace host>' --profile <profile>
databricks current-user me --profile <profile>
databricks serving-endpoints list --profile <profile> -o json
```

The first command lists local profiles without validating them against a workspace. Login opens an OAuth flow and
creates or updates the vendor profile in `~/.databrickscfg`; it does not populate the harness vault. The last two
commands contact the workspace. Identity and listing output may contain private details; summarize with placeholders.
A listed endpoint is not proof of successful inference. Vendor login does not prove a harness SP credential works.

## Jobs and clusters

```bash
databricks jobs list --profile <profile>
databricks jobs get <job-id> --profile <profile>
databricks jobs run-now <job-id> --profile <profile>
databricks clusters list --profile <profile>
databricks clusters get <cluster-id> --profile <profile>
```

`run-now` starts a workload and incurs its compute cost. Use the job id, not a run id, for `jobs get` and `run-now`.
Cluster lookup does not start the cluster.

## Unity Catalog

```bash
databricks catalogs list --profile <profile>
databricks schemas list <catalog> --profile <profile>
databricks tables list <catalog> <schema> --profile <profile>
databricks tables get <catalog>.<schema>.<table> --profile <profile>
```

Catalog and schema are positional arguments. Use the exact three-part name when referring to a table in SQL;
backtick-quote identifier components containing spaces or hyphens.

## Bundles

Run from the bundle directory. The target selects bundle configuration; the profile selects authentication.

```bash
databricks bundle validate --target <target> --profile <profile>
databricks bundle deploy --target <target> --profile <profile>
databricks bundle run <resource-key> --target <target> --profile <profile>
```

`deploy` changes workspace resources; `run` starts the named resource. A resource key is not a numeric job id.

## SQL

```bash
databricks warehouses list --profile <profile>
databricks api post /api/2.0/sql/statements --profile <profile> \
  --json '{"warehouse_id":"<warehouse-id>","statement":"SELECT 1","wait_timeout":"10s"}'
```

Statement submission uses warehouse compute. Read `status` and `statement_id`; a pending statement is not a result.
This is the SQL Statement Execution API through the vendor CLI, not an invented `sql execute` subcommand.

The installed CLI also provides these higher-level SQL helpers:

```bash
databricks experimental aitools tools get-default-warehouse --profile <profile>
databricks experimental aitools tools discover-schema <catalog>.<schema>.<table> --profile <profile>
databricks experimental aitools tools query "SELECT 1" --warehouse <warehouse-id> --profile <profile>
```

Schema discovery includes sample data and SQL counts, not just metadata. Queries can select a warehouse explicitly;
the helper otherwise uses its configured/default warehouse. Keep workspace output local and summarize the result.
