# Go Services: HTTP, SQL, gRPC

Cancellation rules: [performance.md](performance.md#context-rules). The loopback proxy in `internal/proxy/daemon` is
this repository's HTTP server; it sets `ReadHeaderTimeout` on its `http.Server`, as below.

## net/http servers

- A `ServeMux` `GET` pattern also serves `HEAD`; overlapping patterns that cannot be ordered panic at registration.
  Label metrics with `r.Pattern`, not the raw path, to keep cardinality bounded. Prefer the standard mux; add `chi`
  only when it is needed, and avoid fasthttp-style frameworks.
- A zero `http.Server` has no timeouts. Set header, body, write and idle budgets. A streaming response needs a
  per-request write deadline through `http.ResponseController`, not a larger global timeout.
- Bound request bodies with `http.MaxBytesReader`. Strict JSON can reject unknown fields. To reject trailing data,
  decode a second time and require `io.EOF`; `Decoder.More` only reports whether an array or object continues.

### Graceful shutdown

- Wait for `Shutdown` itself: `ListenAndServe` returns `http.ErrServerClosed` as soon as shutdown begins, before it
  finishes. Give `Shutdown` a fresh bounded context, not the cancelled signal context.
- Hijacked connections are not waited for; track them and close them through `RegisterOnShutdown`. On timeout fall
  back to `Close`.
- Behind a load balancer, fail readiness first and allow one probe interval before stopping HTTP; then stop workers,
  then the database and gRPC.

### Middleware

Order: recovery, request id or trace, metrics and logging, auth, route timeout, handler. A wrapping `ResponseWriter`
exposes `Unwrap() http.ResponseWriter` so `ResponseController` still reaches the real one. Recovery re-panics
`http.ErrAbortHandler`.

### http.Client

- Reuse one client and transport per upstream. Clone `http.DefaultTransport` and size idle connections for the real
  concurrency; the default per-host idle limit is 2.
- Set the overall timeout and per-call budgets deliberately. An HTTP error status does not set `err`: check the
  status, read the body to EOF when practical so the connection can be reused, and always close it.
- Keep three budgets apart in an API client: a client-side rate limit, a per-call timeout, and a total retry budget
  with jittered backoff on `429`, `503` and connection resets only. `databricks-sdk-go` defaults are 15 requests per
  second, 60 s per call and 300 s of retries.
- Shared client helpers and timeouts live in `internal/platform/httpx`; look there before building another client.

## database/sql

- `sql.Open` is lazy; `PingContext` checks connectivity at startup. Use one pool per database. Cap open connections
  across all replicas against the server's capacity, then set idle and lifetime limits for the proxy and load.
- Use the context-aware calls, close rows, and check `rows.Err()` after iteration. Translate driver errors inside the
  repository so callers do not depend on the driver.

### Transactions

- Use one helper for begin, deferred rollback and commit (`sql.ErrTxDone` after a commit is expected on the deferred
  rollback).
- Inside a transaction a stray `db.Query` needs a second connection and can deadlock a small pool. Keep locks short and
  make no network calls while holding them. A serialization or deadlock retry repeats the whole transaction.

### NULLs

Scanning NULL into a plain `string` or `int` fails. Use `sql.Null[T]` for explicit validity, a pointer when JSON null
should survive, and `COALESCE` only when NULL and the zero value mean the same thing.

### Query layer

A few queries need only `database/sql`; a SQL-first codebase with many queries defaults to `sqlc`. Use `pgxpool` for
Postgres-specific features or `sqlx` for struct scanning. Avoid an ORM that hides queries unless it is justified.
Run migrations with an external tool, not at application startup.

## gRPC

- Create one `grpc.NewClient` per target and reuse it; DNS resolution with round-robin handles headless service
  endpoints.
- Embed `UnimplementedXServer` by value. Map domain and downstream errors at the boundary: the text of `Internal`
  reaches clients, and a plain Go error becomes `Unknown`. Log the detail and send a safe status message.
- Prefer streaming to raising the default 4 MB receive limit. Register the health service, keep production reflection
  off, and bound `GracefulStop` with a fallback to `Stop`.
- Unary interceptors do not cover streams: register the stream counterparts for recovery, tracing, logging, auth and
  validation. Carry deadlines downstream; retry only when the operation and status allow it.

### Streaming

A client receiving a stream drains it to EOF. Client streaming ends with `CloseAndRecv`. Bidirectional streams close
the send side, drain the receive side and cancel on exit. `Send` can block behind a slow peer, so producer loops must
watch the stream context for cancellation to release them.
