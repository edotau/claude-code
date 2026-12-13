# Go Concurrency and Performance

Measure before tuning; the checks that apply to this repository are in [tools.md](tools.md).

## Goroutine lifetime rules

- Every goroutine has an exit and a waiter. A library constructor exposes a blocking `Run(ctx)` and starts no hidden
  goroutines.
- A caller that times out can strand a sender: give a single-result channel a buffer of one, or make the send
  cancellable. `proc.Run` (`internal/platform/proc/run.go`) uses a buffered `done` channel for this reason.
- Go 1.27 reports leaks: `pprof.Lookup("goroutineleak")` and `/debug/pprof/goroutineleak` list goroutines blocked on a
  primitive nothing can reach. A primitive reachable from a global or a runnable goroutine's locals is missed, so a
  clean profile is evidence, not proof. Go 1.26 needed `GOEXPERIMENT=goroutineleakprofile`.
- A parent cannot recover a child's panic ([errors.md](errors.md#panics)).
- Prefer a bounded helper to a custom pool unless workers need state, priorities or draining on shutdown. In this
  repository that is `parallel.Map` / `parallel.ForEach` (below). Size CPU work to `GOMAXPROCS`, I/O work to the
  downstream limit.

## Bounded fan-out: `parallel.Map`

`parallel.Map(ctx, workers, items, fn)` in `internal/platform/parallel/pool.go` runs `fn` over `items` with at most
`workers` goroutines (zero or less means `GOMAXPROCS`), keeps input order, cancels the derived context on the first
error and waits for every worker before returning. On failure it returns no partial slice.

- Pass the derived context into work that can be cancelled; a callback that ignores it delays the final wait.
- Each output index has one writer, and the wait publishes the writes. Do not return the slice before the wait.
- Do not replace it with a goroutine per item to shorten the loop: unbounded fan-out multiplies open files,
  processes and downstream load.
- It lives in `platform`, so call it from any layer above; it must not import anything internal.

## Choosing how work flows

Three decisions from the [Go Patterns catalog](https://github.com/tmrts/go-patterns/tree/master) matter before sizing
a channel or starting workers:

- **Does the producer need to run independently?** For a synchronous traversal, keep a plain loop. If callers need
  lazy iteration across an API, Go 1.23+ supports `iter.Seq[T]`: return as soon as `yield(item)` returns false.
  A caller can `break` after one item without draining a channel or cancelling a producer. Use a channel when the
  producer really is asynchronous, and give it a [cancellable send](#cancellable-pipeline-stage).
  A paginated API gets a lazy iterator plus a bounded drain (`databricks-sdk-go` `listing.ToSliceN(ctx, it, n)`), and
  deduplicates by id when pages are offsets that shift under concurrent writes (`listing.NewDedupeIterator`).
- **Who must see each item?** Workers reading one channel divide the work; they do not each receive a copy. For
  notifications to every subscriber, give each subscription its own delivery path and decide what happens when it
  fills. Coalescing progress is fine if only the latest value matters; a required event needs backpressure or replay.
  The [device event stream](../../../internal/ops/devices/events.go) disconnects a stalled client, then replays from
  its last event ID or sends a snapshot if history expired. A snapshot restores state, not every missed transition.
- **Can a slow upstream occupy every worker?** A global worker limit caps total load but does not reserve progress
  for other upstreams. When they must progress independently, partition capacity by upstream (a *bulkhead*) within
  the total budget. Workflow leaves already have `Config.ProviderSlots` in the [runner](../../../internal/workflow/slots.go).
  When designing admission, do not occupy a global slot while waiting for an upstream slot; make the wait cancellable
  and release acquired slots on every exit. Stall one upstream at capacity and check that another can still finish.

## Child processes and cancellation

Run captured child commands through `proc.Run(ctx, proc.Spec{...})`. It starts the child in its own process group; on
cancellation it sends `SIGTERM` to the group, waits the grace interval, then sends `SIGKILL` to the group even if the
leader already exited, and joins the context, signal and wait errors. Killing only the leader leaves descendants
holding the output pipes.

- It uses `context.WithoutCancel(ctx)` only to replace the default leader-only kill with group handling; it still
  watches the original `ctx`. `cmd.WaitDelay` bounds pipe draining when a descendant keeps an inherited descriptor open.
- Keep the result with the error: stdout, stderr and the exit code explain a failure.
- `liveness_other.go` has no process groups; do not promise group cleanup there.
- Keep these properties when simplifying the goroutine and the buffered completion channel.

## Channels and select

- Set drained inputs to nil to remove them from a merge `select`. A loop with a `default` case can busy-spin.
- Ready cases are chosen pseudo-randomly; check `ctx.Err()` before the `select` so existing cancellation wins.
- Close a multi-sender output only after all senders finish; every pipeline send must allow downstream cancellation.
- With a module at Go 1.23 or later, unreferenced timers are collected and channel timers leave no stale tick after
  `Stop`/`Reset`; older modules need the old drain logic. Reuse a timer when allocation matters.

## sync and atomic gotchas

- A concurrent map access failure is fatal and not recoverable. `sync.Map.Range` is not a snapshot; use `sync.Map` for
  write-once or disjoint keys, not overlapping updates or a length requirement.
- Recursive `RLock` can deadlock behind a waiting writer. A lock upgrade means release, lock, then re-check. A locking
  method calling another locking method deadlocks; keep unlocked helpers separate.
- Keep I/O, channel operations and callbacks outside locks. Measure before choosing `RWMutex`.
- An atomic protects one value, not a multi-field invariant; publish an immutable struct through one atomic pointer.
- `WaitGroup.Go` neither propagates errors nor cancels siblings. `OnceFunc`/`OnceValue` repeat a panic on later calls;
  plain `Once` marks the panicking call done and never retries it.

## context rules

- Store a context only in a struct that represents one request's lifetime. A derived deadline cannot extend its
  parent's.
- Detached work uses `WithoutCancel` to keep values and gets its own timeout. `AfterFunc` runs its callback in a
  separate goroutine; stop it when the work completes. HTTP shutdown: [services.md](services.md#graceful-shutdown).
- Context values are immutable request metadata, not configuration or dependencies; use a private key type and typed
  accessors.
- Do not log expected cancellation as a failure. CPU loops and blocking sends need cancellation checks; callers of
  context-aware APIs need no extra polling.

## Cancellable pipeline stage

Both the receive and the send watch `ctx.Done()`, so a stopped consumer never strands the sender:

```go
func stage(ctx context.Context, in <-chan Item) <-chan Out {
	out := make(chan Out)
	go func() {
		defer close(out)
		for {
			select {
			case v, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- transform(v):
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
```

For idempotent shutdown, guard `close(r.done)` with a `sync.Once` so a second call does not panic.

## Measure first

Rule out upstream waits before tuning CPU or GC. Change one thing and compare one metric, on a comparable machine and
workload. Profiles answer different questions:

| Question | Evidence |
| --- | --- |
| CPU vs waiting | CPU profile vs block/mutex/goroutine profiles or an execution trace |
| Allocation churn vs retained heap | `alloc_objects`/`alloc_space` vs `inuse_space` |
| Escapes or failed inlining | `go build -gcflags='-m=2' ./internal/<pkg>` |
| Change from a baseline | `go tool pprof -diff_base=old.pprof new.pprof` |

Use `pprof.Do` labels to separate handlers. Fewer allocations come before runtime tuning. Keep the measured delta and
the platform in the report; a code comment states the invariant of the optimization, not the numbers.

## Allocations and escape analysis

- `leaking param` in `-m=2` output can push an allocation to the caller: consider an API that writes into a
  destination buffer. Interface boxing and formatting in hot loops can allocate; read the compiler output rather than
  assuming a conversion is free.
- A substring or subslice keeps its whole backing allocation alive; clone when retaining a small part of a large buffer.
- Copying a used `strings.Builder` panics. `unsafe.String` needs backing bytes that stay alive and unmodified.
  Composition of writes: [style.md](style.md#strings).

## sync.Pool

Use it for frequent, short-lived scratch objects, not as a durable cache or a limit on live objects: the GC may drop
entries. Store pointers so slice headers are not boxed, clear references on return, and discard oversized buffers. Copy
results out before returning storage to the pool; never expose pooled memory to a caller.

## Slices and maps

- Appending through a subslice can overwrite the parent's tail: cap it with `s[lo:hi:hi]` or clone before handing it
  out. The same hazard is why registry boundaries return copies (`ProviderSpec.Clone`,
  `internal/provider/registry/model.go`): a value receiver does not isolate maps or slices.
- `slices.Clip` keeps the backing array; only a copy releases it. Truncating a pointer slice keeps the removed objects
  alive unless cleared; `slices.Delete` and `slices.Compact` clear their vacated tail.
- Do not depend on growth ratios or size classes; they change between releases.
- `delete` and `clear` do not shrink a map's storage; copy the survivors into a new map to release it. Large inline
  values are copied on read; pointer values trade the copies for allocations and GC scanning. Measure at realistic
  cardinality.
- A clone is only as deep as its code: `cloneOptions` handles `map[string]any` and `[]any`, so a new mutable option
  shape needs the copy logic extended.

## Struct layout and locality

Reorder fields only for a measured hot path or a very large object count; otherwise group by meaning. A trailing
zero-size field adds padding. Pad counters against false sharing only when measurements show scaling getting worse
across cores. Prefer slices to linked lists unless removal through a held handle is required. Profile before writing
assembly or SIMD, keep a pure-Go fallback, and batch cgo calls.

## Agent, tool, and workflow performance (this repo)

Apply these repo-wide strategies across `internal/workflow`, `internal/tools/toolset`,
`internal/bank`, and `internal/dbsqlx` before inventing custom pools, caches, or streaming loops (architecture map:
`docs/reference/core-concepts.md`):

- **Streaming & delta coalescing (`internal/workflow/stream.go`):** prefer `Engine.RunStream` over full-response
  buffering for long or interactive runs. Size channels to the consumer (`WithBufferSize`: 25–50 real-time, 64 default
  / 50–100 interactive, 200–500 batch), coalesce deltas with `WithFlushInterval` (10ms / 100ms / 500ms), drop verbose
  payloads with `WithTextOnly`, and cap wall time with `WithStreamTimeout`. Keep the `streamSink` invariant: producers
  never block on slow readers, and `Stream.Wait()` abandons unread channels without leaking the forwarder goroutine.
- **DAG, fan-out & fail-fast (`internal/workflow`):** replace sequential chains of
  independent steps with `workflow.Parallel`, `workflow.DAG`, or `kind: fan_out`. Use `ParallelFailFast`
  (`context.WithCancelCause`) to cancel siblings on the first hard failure without leaking cancel noise,
  `ParallelBestEffort` for partial-result fan-out, and `workflow.BoundedExecutor` to share one concurrency budget across
  nested workflows. Never use unbounded `go func()` fan-out or `context.Background()` inside worker loops.
- **Early exit & cheap pre-passes:** return `workflow.ErrEarlyExit` from a handler when a fast lookup or check settles
  the outcome and downstream stages can be skipped cleanly; gate expensive LLM stages behind pure-Go pre-passes
  (`review run --no-llm`, `when:` guards).
- **Tool optimization (`internal/tools/toolset`, `internal/agents/mcp.go`):**
  - Register heavy tools with `RegisterLazy(spec, loader)` (per-entry single-flight init) so `List()`/`Names()`/`Spec()`
    stay cheap. Mount MCP servers lazily only when declared in `uses: [mcp:<name>]`; initialize driver registries
    lazily on first agent stage.
  - Configure `WithTimeout` (fast 5s, standard 30s, slow 60s+), `WithMaxConcurrentTools`, `WithToolCaching(ttl, max)`
    for `Idempotent && Cacheable` tools (never cache mutating or volatile local reads), and `WithRetry` for transient
    `ToolError`s.
- **Memory, sessions & cleanup (`internal/bank`, `internal/dbsqlx`):** bound working-memory growth with
  `WorkingMemory.SetMaxSessions`, isolate `fan_out` slices via COW `ForkSession`/`CommitSession`, open parallel
  read-only stores with `bank.OpenReadOnlyContext`, cap `Recall` (`MaxBytes`/`Limit`) and `dbsqlx` `BuildContext` /
  `GetHistory` limits, and `defer Close()` on every store, MCP client, and driver registry.
- **Model tiering & batching:** keep simple/mechanical stages on `tier: fast`, batch closely related small queries into
  one structured call when independence is not needed, and avoid N sequential LLM round-trips where one pass suffices.
- **Benchmarks:** run `make bench` (`go test -bench=. -benchmem` over `internal/workflow`,
  `internal/tools/toolset`, and `internal/bank`: `BenchmarkDAG`, `BenchmarkFanOut`, `BenchmarkStreamTextOnly`,
  `BenchmarkFailFastCancel`, `BenchmarkStreamSink`, `BenchmarkCallTool`, `BenchmarkRecall`) and compare profiles with
  `go tool pprof -diff_base`.

## Runtime tuning

`GOMEMLIMIT` is soft and excludes cgo and mmap memory; leave container headroom. It cannot rescue a live set larger
than the limit. Go 1.25+ adapts `GOMAXPROCS` to cgroup limits; remeasure GC tuning after a runtime upgrade. Memory
ballast is obsolete. PGO needs representative CPU profiles and a refresh after large refactors, not a synthetic loop.
