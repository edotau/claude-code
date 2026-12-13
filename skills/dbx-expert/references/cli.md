# Databricks CLI workflows (`bin/databricks`)

Run `databricks -p <profile> ...` (`<profile>` = `dev`, `qa`, or `prod`) through the harness-installed `bin/databricks`
shim. Replace every angle-bracket placeholder and keep real workspace hostnames, user emails, and row payloads out of
shared summaries.

## In-memory vault shim and Unified Auth hygiene

`claude-code install` writes `bin/databricks` ahead of the native vendor CLI (`/opt/homebrew/bin/databricks`,
`/usr/local/bin/databricks`, or `~/.local/bin/databricks`):

- **In-memory credential injection:** unless `DATABRICKS_HOST` and `DATABRICKS_TOKEN` are already set (or the command is
  a local passthrough: `version`, `help`, `completion`, `auth`), `bin/databricks` execs
  `claude-code databricks env --exec --native <vendor-bin> -- "$@"`.
- **Principal precedence & env scrubbing:** `databricks env` mints a Bearer token from `state/vault-v1.db` (`m2m`
  service principal first, falling back to `oauth` user token; pin one explicitly via
  `claude-code databricks env -p dev --auth oauth --exec -- <subcommand> ...`), consumes `-p`/`--profile`, scrubs
  conflicting Databricks Unified Auth variables (`DATABRICKS_CONFIG_PROFILE`, `DATABRICKS_CLIENT_ID`,
  `DATABRICKS_CLIENT_SECRET`, `DATABRICKS_AUTH_TYPE`), and exports `DATABRICKS_CLI_DISABLE_TELEMETRY=1`.
- **Zero shadow config files:** no `state/databricks/databrickscfg` file is written and `~/.databrickscfg` needs zero
  plaintext secrets while retaining non-auth settings (`warehouse_id`, bundle defaults).

Verify active identity and command syntax on the installed CLI v0.240+ / v1.27+ binary:

```bash
databricks -v
databricks current-user me -p <profile>
claude-code databricks env -p <profile> --auth oauth --exec -- current-user me
```

`--exec` runs the `--native` binary (default: the vendor `databricks`) with the arguments after `--`, so name the
subcommand, not `databricks` again; for another program pass `--native "$(command -v go)"`. Each Bash call is a new
shell: an `export DATABRICKS_CONFIG_PROFILE=<p>` in one call is gone in the next, so chain it in the same call or pass
`-p` (the shim scrubs that variable anyway). `--skills-invoked` exists only on CLI v1.27.0 or later.

## Unity Catalog (positional arguments)

Current Databricks CLI releases take `<catalog>` and `<schema>` as positional arguments rather than legacy
`--catalog-name` / `--schema-name` flags, and take three-part dot notation for single-object lookups:

```bash
databricks catalogs list -p <profile>
databricks schemas list <catalog> -p <profile>
databricks tables list <catalog> <schema> -p <profile>
databricks tables get <catalog>.<schema>.<table> -p <profile> -o json
databricks volumes list <catalog> <schema> -p <profile>
databricks volumes read <catalog>.<schema>.<volume> -p <profile> -o json
databricks fs ls dbfs:/Volumes/<catalog>/<schema>/<volume> -p <profile>
```

Backtick-quote SQL identifier segments that contain hyphens or spaces (`` `<catalog>`.`<schema>`.`<table>` ``).

## Serving Endpoints and Unity AI Gateway

```bash
databricks serving-endpoints list -p <profile> -o json
databricks serving-endpoints get <endpoint-name> -p <profile> -o json
databricks ai-gateway -h
```

Inspect both `state.ready` (`READY`) and `state.config_update` (`NOT_UPDATING`, `IN_PROGRESS`, `UPDATE_FAILED`) before
routing traffic to an endpoint. For `system.ai.*` models, UC grants, and `ai-gateway` operations, see
[unity-gateway](unity-gateway.md).

## Jobs and clusters

```bash
databricks jobs list -p <profile>
databricks jobs get <job-id> -p <profile> -o json
databricks jobs run-now <job-id> -p <profile>
databricks jobs get-run <run-id> -p <profile> -o json
databricks clusters list -p <profile>
databricks clusters get <cluster-id> -p <profile> -o json
```

`jobs get` and `jobs run-now` take `<job-id>`; `jobs get-run` and `jobs get-run-output` take `<run-id>` (or individual
task `run_id` values on multi-task jobs). `run-now` starts billable compute immediately. For serverless GPU training via
`databricks air`, see [air](air.md).

```bash
databricks jobs repair-run -p <profile> \
  --json '{"run_id": <run-id>, "rerun_tasks": ["<task>"], "rerun_dependent_tasks": true}'
```

- A repair picks tasks by run state, not by the disabled flag: a disabled task named in `rerun_tasks` runs, and
  `rerun_dependent_tasks` also reruns disabled tasks downstream. Never enable a task in the job for one repair.
- `trigger.table_update` must watch only tables other jobs or pipelines write, never a table the job writes itself.

## SQL warehouses, Statement Execution, and Genie (`experimental aitools`)

Submit bounded SQL queries through the Statement Execution REST endpoint or `experimental aitools` (the vendor CLI has
no `databricks sql execute` subcommand):

```bash
databricks warehouses list -p <profile>
databricks api post /api/2.0/sql/statements -p <profile> \
  --json '{"warehouse_id":"<warehouse-id>","statement":"SELECT 1 AS ok","wait_timeout":"10s"}'
databricks api get /api/2.0/sql/statements/<statement-id> -p <profile>
```

Check `status.state` (`SUCCEEDED`, `PENDING`, `RUNNING`, `FAILED`, `CANCELED`); a `PENDING` or `RUNNING` response has
not yet returned rows.

For interactive schema inspection, warehouse execution, and Genie Data Discovery helpers bundled in the vendor CLI:

```bash
databricks experimental aitools tools get-default-warehouse -p <profile>
databricks experimental aitools tools discover-schema <catalog>.<schema>.<table> -p <profile>
databricks experimental aitools tools query "SELECT COUNT(*) FROM <catalog>.<schema>.<table>" \
  --warehouse <warehouse-id> -p <profile>
databricks api get /api/2.0/genie/spaces -p <profile>
```

`discover-schema` samples live table rows and computes counts on warehouse compute; summarize column types and counts
locally without pasting raw business records.

## Declarative Automation Bundles (DABs)

Run bundle commands from the directory containing `databricks.yml`. `-t <target>` selects the bundle deployment target;
`-p <profile>` injects the matching workspace credential:

```bash
databricks bundle validate -t dev -p dev
databricks bundle deploy -t dev -p dev
databricks bundle run <resource-key> -t dev -p dev
```

`<resource-key>` is the YAML key under `resources.jobs` or `resources.pipelines`, not a numeric workspace `<job-id>`.

## Databricks Apps and Lakebase Postgres

Manage Databricks Apps (`databricks apps`) and Lakebase managed Postgres instances (`databricks database`):

```bash
databricks apps list -p <profile>
databricks apps get <app-name> -p <profile> -o json
databricks apps deploy <app-name> --source-code-path /Workspace/Users/<principal>/<app> -p <profile>

databricks database list-database-instances -p <profile>
databricks database get-database-instance <instance-name> -p <profile> -o json
databricks database generate-database-credential \
  --json '{"instance_names":["<instance-name>"]}' -p <profile>
```

`generate-database-credential` mints a short-lived OAuth Postgres password token. Pass minted database credentials in
memory only; never write them to `.pgpass`, tracked files, or terminal logs.

## Unfamiliar CLI groups and `llms.txt`

Before guessing flags on a new or experimental CLI surface:

1. Run `databricks <group> -h` and `databricks <group> <subcommand> -h` to confirm positional vs flag arguments on the
   installed binary.
2. Fetch `https://docs.databricks.com/llms.txt` (via `claude-code network fetch https://docs.databricks.com/llms.txt` or
   `skills/web-explorer/SKILL.md`) to locate the current REST API or CLI specification page for unfamiliar Databricks
   product surfaces.
