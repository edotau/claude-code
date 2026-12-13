# Databricks Go SDK (`databricks-sdk-go`)

Use `github.com/databricks/databricks-sdk-go` for multi-step workspace automation, typed pagination, waiters, or a Go
tool that talks to a workspace. For one-off inspections, `bin/databricks` in [cli](cli.md) needs no program. Keep
workspace hostnames, tokens, and customer rows out of source files and logs. The harness module does not import the
SDK: these programs live in a scratch module. Every example below compiles against `v0.210.0`.

## Run a scratch program with in-memory vault credentials

```bash
mkdir -p /tmp/dbxgo && cd /tmp/dbxgo && go mod init dbxgo
go get github.com/databricks/databricks-sdk-go@v0.210.0     # pin: generated APIs change between releases
claude-code databricks env -p dev --native "$(command -v go)" --exec -- run .
```

- **`--exec` runs the binary `--native` names** (the vendor `databricks` by default) with `DATABRICKS_HOST` and
  `DATABRICKS_TOKEN` minted from `state/vault-v1.db` (`m2m` first, then `oauth`; `--auth` pins one). It scrubs
  `DATABRICKS_CONFIG_PROFILE`, `DATABRICKS_CLIENT_ID`, `DATABRICKS_CLIENT_SECRET` and `DATABRICKS_AUTH_TYPE`, so the
  token never reaches the shell environment, `.databrickscfg` or a file. `-- run .` is `go run .`.
- **Unified auth:** `databricks.NewWorkspaceClient()` with no config reads that pair (`w.Config.AuthType` is `pat`),
  and the same call works unchanged inside a Databricks job or app. `&databricks.Config{Profile: "<profile>"}` reads
  `~/.databrickscfg` instead; the harness keeps no secrets there.
- **Client defaults** (`config.Config`): 15 requests per second (`RateLimitPerSecond`, `DATABRICKS_RATE_LIMIT`), 60 s
  per HTTP call (`HTTPTimeoutSeconds`), 300 s of retries with jittered backoff on `429`, `503` and connection resets
  (`RetryTimeoutSeconds`; negative retries forever). Raise the rate limit only for a workspace that allows it.

## Identity and account clients

```go
func identity(ctx context.Context) error {
	w, err := databricks.NewWorkspaceClient()
	if err != nil {
		return fmt.Errorf("workspace client: %w", err)
	}
	me, err := w.CurrentUser.Me(ctx, iam.MeRequest{})
	if err != nil {
		return fmt.Errorf("current user: %w", err)
	}
	fmt.Println("authenticated:", me.Id != "", "active:", me.Active)
	a, err := databricks.NewAccountClient(&databricks.Config{Profile: "<account profile>"})
	if err != nil {
		return fmt.Errorf("account client: %w", err)
	}
	wss, err := a.Workspaces.List(ctx)
	if err != nil {
		return fmt.Errorf("list workspaces: %w", err)
	}
	fmt.Println("workspaces:", len(wss)) // counts, not hostnames: keep identifiers out of logs
	return nil
}
```

## Long-running operations: waiters

A call that starts work (`Clusters.Create`, `Jobs.RunNow`, `Warehouses.Start`, `ServingEndpoints.Create`) returns a
waiter: `.Get()` waits up to 20 minutes, `.GetWithTimeout(d)` sets the bound, and the waiter carries the id
(`wait.ClusterId`, `wait.RunId`) before the wait ends. `XxxAndWait(..., retries.Timeout(...))` still compiles, but its
options are deprecated in favour of the waiter. A finished wait means the lifecycle ended, not that the work
succeeded: check the result state.

```go
func clusterJob(ctx context.Context, w *databricks.WorkspaceClient) error {
	versions, err := w.Clusters.SparkVersions(ctx)
	if err != nil {
		return err
	}
	lts, err := versions.Select(compute.SparkVersionRequest{Latest: true, LongTermSupport: true})
	if err != nil {
		return err
	}
	nodes, err := w.Clusters.ListNodeTypes(ctx)
	if err != nil {
		return err
	}
	node, err := nodes.Smallest(compute.NodeTypeRequest{LocalDisk: true, MinMemoryGB: 16})
	if err != nil {
		return err
	}
	wait, err := w.Clusters.Create(ctx, compute.CreateCluster{
		ClusterName: "<cluster name>", SparkVersion: lts, NodeTypeId: node,
		NumWorkers: 1, AutoterminationMinutes: 30,
	})
	if err != nil {
		return fmt.Errorf("create cluster: %w", err)
	}
	cluster, err := wait.GetWithTimeout(20 * time.Minute) // RUNNING, or the cluster's own failure message
	if err != nil {
		return fmt.Errorf("cluster %s did not start: %w", wait.ClusterId, err)
	}
	// Delete terminates the cluster; the definition and the job stay in the workspace.
	defer func() { _, _ = w.Clusters.Delete(ctx, compute.DeleteCluster{ClusterId: cluster.ClusterId}) }()

	job, err := w.Jobs.Create(ctx, jobs.CreateJob{
		Name: "<job name>",
		Tasks: []jobs.Task{{
			TaskKey:           "notebook",
			ExistingClusterId: cluster.ClusterId,
			NotebookTask:      &jobs.NotebookTask{NotebookPath: "/Workspace/<notebook path>"},
		}},
	})
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	runWait, err := w.Jobs.RunNow(ctx, jobs.RunNow{JobId: job.JobId})
	if err != nil {
		return fmt.Errorf("run job %d: %w", job.JobId, err)
	}
	run, err := runWait.GetWithTimeout(time.Hour) // TERMINATED or SKIPPED, whatever the outcome
	if err != nil {
		return fmt.Errorf("run %d: %w", runWait.RunId, err)
	}
	if run.State == nil || run.State.ResultState != jobs.RunResultStateSuccess {
		return fmt.Errorf("run %d ended %v", run.RunId, run.State)
	}
	for _, t := range run.Tasks { // each task has its own run id; the parent run id has no output
		out, err := w.Jobs.GetRunOutputByRunId(ctx, t.RunId)
		if err != nil {
			return fmt.Errorf("output of task %q: %w", t.TaskKey, err)
		}
		_ = out.NotebookOutput
	}
	return nil
}
```

## SQL statements and warehouses

Bind literal values with `Parameters`; build catalog, schema and table names from validated constants, never from
untrusted input. `WaitTimeout` (`5s`..`50s`) holds the call open; `OnWaitTimeout: CONTINUE` returns a pending statement
to poll instead of cancelling it. A result over one chunk (`Manifest.TotalChunkCount > 1`) is fetched chunk by chunk.

```go
func statement(ctx context.Context, w *databricks.WorkspaceClient) ([]map[string]string, error) {
	const warehouse = "<warehouse-id>"
	if _, err := w.Warehouses.StartAndWait(ctx, sql.StartRequest{Id: warehouse}); err != nil {
		return nil, fmt.Errorf("start warehouse: %w", err)
	}
	res, err := w.StatementExecution.ExecuteStatement(ctx, sql.ExecuteStatementRequest{
		WarehouseId:   warehouse,
		Statement:     "SELECT id, status FROM <catalog>.<schema>.<table> WHERE score >= :min_score LIMIT 25",
		Parameters:    []sql.StatementParameterListItem{{Name: "min_score", Value: "0.9", Type: "DOUBLE"}},
		WaitTimeout:   "30s",
		OnWaitTimeout: sql.ExecuteStatementRequestOnWaitTimeoutContinue,
	})
	if err != nil {
		return nil, fmt.Errorf("execute: %w", err)
	}
	for res.Status != nil && (res.Status.State == sql.StatementStatePending ||
		res.Status.State == sql.StatementStateRunning) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		id := res.StatementId
		if res, err = w.StatementExecution.GetStatementByStatementId(ctx, id); err != nil {
			return nil, fmt.Errorf("poll %s: %w", id, err)
		}
	}
	if res.Status == nil || res.Status.State != sql.StatementStateSucceeded {
		return nil, fmt.Errorf("statement %s: %v", res.StatementId, res.Status)
	}
	cols, data := res.Manifest.Schema.Columns, res.Result.DataArray
	for i := 1; i < res.Manifest.TotalChunkCount; i++ {
		chunk, err := w.StatementExecution.GetStatementResultChunkNByStatementIdAndChunkIndex(ctx, res.StatementId, i)
		if err != nil {
			return nil, fmt.Errorf("chunk %d: %w", i, err)
		}
		data = append(data, chunk.DataArray...)
	}
	rows := make([]map[string]string, 0, len(data))
	for _, r := range data {
		row := make(map[string]string, len(cols))
		for j, c := range cols {
			row[c.Name] = r[j]
		}
		rows = append(rows, row)
	}
	return rows, nil
}
```

## Unity Catalog, Volumes and errors

List calls return a lazy `listing.Iterator[T]` (`HasNext(ctx)`, `Next(ctx)`) that fetches pages on demand; `ListAll`
drains it into a slice, and `listing.ToSliceN(ctx, it, n)` stops after `n`. Errors come back as `*apierr.APIError`
(`ErrorCode`, `StatusCode`, `Message`) and match sentinels with `errors.Is`: `databricks.ErrResourceDoesNotExist`,
`ErrNotFound`, `ErrPermissionDenied`, `ErrUnauthenticated`, `ErrResourceAlreadyExists`, `ErrTooManyRequests`. Unity
Catalog answers a missing grant and a missing object alike, so treat "does not exist" as "or not granted".

```go
func unityCatalog(ctx context.Context, w *databricks.WorkspaceClient) error {
	cats, err := w.Catalogs.ListAll(ctx, catalog.ListCatalogsRequest{})
	if err != nil {
		return err
	}
	fmt.Println("catalogs:", len(cats))
	it := w.Tables.ListSummaries(ctx, catalog.ListSummariesRequest{CatalogName: "<catalog>", SchemaNamePattern: "<schema>"})
	first, err := listing.ToSliceN(ctx, it, 100) // stops paging after 100 rows
	if err != nil {
		return err
	}
	fmt.Println("tables:", len(first))
	tbl, err := w.Tables.GetByFullName(ctx, "<catalog>.<schema>.<table>")
	if errors.Is(err, databricks.ErrResourceDoesNotExist) {
		return fmt.Errorf("table missing or not granted: %w", err)
	}
	if err != nil {
		return err
	}
	_ = tbl.Columns
	if _, err := w.Schemas.Create(ctx, catalog.CreateSchema{Name: "<new schema>", CatalogName: "<catalog>"}); err != nil {
		var ae *apierr.APIError
		if !errors.As(err, &ae) || ae.ErrorCode != "SCHEMA_ALREADY_EXISTS" {
			return fmt.Errorf("create schema: %w", err)
		}
	}
	if _, err := w.Volumes.Create(ctx, catalog.CreateVolumeRequestContent{
		CatalogName: "<catalog>", SchemaName: "<new schema>", Name: "<volume>", VolumeType: catalog.VolumeTypeManaged,
	}); err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	f, err := os.Open("<local file>")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return w.Files.Upload(ctx, files.UploadRequest{
		FilePath: "/Volumes/<catalog>/<new schema>/<volume>/<file>", Contents: f, Overwrite: true,
	})
}
```

## Serving, Vector Search and the AI Gateway

Endpoint state (`State.Ready`, `State.ConfigUpdate`) shows readiness and a rollout in progress; `ServingEndpoints.Query`
sends one chat request to `/serving-endpoints`. The SDK has no client for the Unity AI Gateway's Open Responses route,
so build a plain `net/http` request and let `w.Config.Authenticate` add the same credentials the SDK uses.

```go
func servingAndSearch(ctx context.Context, w *databricks.WorkspaceClient) error {
	eps, err := w.ServingEndpoints.ListAll(ctx)
	if err != nil {
		return err
	}
	for _, ep := range eps {
		if ep.State != nil {
			fmt.Println(ep.Name, ep.State.Ready, ep.State.ConfigUpdate)
		}
	}
	resp, err := w.ServingEndpoints.Query(ctx, serving.QueryEndpointInput{
		Name:      "databricks-<model>",
		Messages:  []serving.ChatMessage{{Role: serving.ChatMessageRoleUser, Content: "Reply with OK."}},
		MaxTokens: 16,
	})
	if err != nil {
		return fmt.Errorf("query: %w", err)
	}
	_ = resp.Choices
	q, err := w.VectorSearchIndexes.QueryIndex(ctx, vectorsearch.QueryVectorIndexRequest{
		IndexName: "<catalog>.<schema>.<index>", Columns: []string{"<id column>", "<text column>"},
		QueryText: "<search text>", NumResults: 5,
	})
	if err != nil {
		return err
	}
	if q.Result != nil {
		_ = q.Result.DataArray
	}
	return nil
}

// gatewayResponses calls the Unity AI Gateway (system.ai.<id>) with the SDK's credentials on a plain request.
func gatewayResponses(ctx context.Context, w *databricks.WorkspaceClient) (*http.Response, error) {
	body := strings.NewReader(`{"model":"system.ai.<model>","input":"Reply with OK.","max_output_tokens":16}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(w.Config.Host, "/")+"/ai-gateway/mlflow/v1/responses", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := w.Config.Authenticate(req); err != nil {
		return nil, fmt.Errorf("authenticate: %w", err)
	}
	return http.DefaultClient.Do(req) // the caller checks StatusCode and closes Body
}
```

Direct SDK inference bypasses the harness loopback proxy (`127.0.0.1:18765`): it proves upstream reachability, not a
harness route plan or a usage ledger row. Wire differences between the two surfaces: [wires](wires.md).

## Testing code that uses the SDK

`github.com/databricks/databricks-sdk-go/experimental/mocks` has generated mocks
(`mocks.NewMockWorkspaceClient(t)`, then `w.GetMockClustersAPI().EXPECT()...`). A `listing.SliceIterator[T]` stands in
for a list call, and `qa/poll.Simple(v)` fills a waiter's `Poll` field. Tests stay hermetic: no live workspace.

## Reference documentation

- Go SDK: <https://pkg.go.dev/github.com/databricks/databricks-sdk-go>, examples in its `examples/` folder, and
  `CHANGELOG.md` before moving the pinned version.
- Workspace REST API: <https://docs.databricks.com/api/workspace/introduction>
- LLM index for current Databricks surfaces: <https://docs.databricks.com/llms.txt>
