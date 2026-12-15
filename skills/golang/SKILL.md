---
name: golang
description: >-
  Go idioms, concurrency, error handling, performance, and tooling for this repo. Use for writing, reviewing, or
  debugging Go code; not for non-Go code.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/**/*.go"
    - "cmd/**/*.go"
  version: "1.0.0"
---

# Go

Load the reference for the task, two at most. Project rules win over the generic advice in the references: layout and
size caps are in `CLAUDE.md` and `rules/quality.md`, and the layer table is `internal/assets/layers.toml`.
Verification order: `rules/quality.md` -> Verification Order.

| Task | Reference |
| --- | --- |
| Iterators, broadcast vs work queues, per-upstream limits, goroutine lifetime, cancellation, contention, allocation, GC | [performance.md](references/performance.md) |
| Build loop, binary size, init cost, inlining, memory layout, buffers, strings/JSON, hot loops, lock scope, cgo | [systems.md](references/systems.md) |
| Error boundaries, wrapping, joined cleanup errors, panics | [errors.md](references/errors.md) |
| Stdlib-first ladder, version gating, strings, embedding, construction, refactoring | [style.md](references/style.md) |
| File moves, `EXDEV`, name conflicts, untrusted paths, atomic writes | [files.md](references/files.md) |
| Reviewing a Go design doc or spec before implementation | [spec-review.md](references/spec-review.md) |
| Flags, signals, modules, code lookup, observability, the commands that check Go | [tools.md](references/tools.md) |
| HTTP shutdown, SQL transactions, gRPC streams | [services.md](references/services.md) |

## In this repository

Start with the owning package, its layer and its callers, and reuse a lower-layer helper before writing a second one.

- **Layers.** Dependencies run from the highest rank down to rank 0; a layer never imports one below it in
  `layers.toml`. The `core` layer sets `within = "free"`, so core packages may import each other; the other layers
  keep their units isolated, so shared behavior moves down or is passed in from a higher composition point.
  `claude-code graph check` reports violations; `graph dependents <pkg>` and `graph pkgs` show the edges.
- **Wiring.** Constructors, not `init()` or blank-import registration: `internal/cli/root.go` builds the app with
  `NewApp(verbs...)`, and `DefaultApp` names each constructor. A new dependency appears at that composition point.
- **Resource helpers.** Child processes with a process group: `proc.Run` in `internal/platform/proc`. Whole-file
  replacement: `fsx.WriteAtomic` in `internal/platform/fsx`. Bounded ordered fan-out: `parallel.Map` in
  `internal/platform/parallel`. Cleanup errors: `errors.Join`. Details live in the references named above.
- **Workflow, tool & memory primitives.** Reuse the repo's converged runtime helpers before writing custom pools,
  caches, or registries (see `docs/reference/core-concepts.md` and [performance.md](references/performance.md)):
  - `toolset.NewRegistry` (`internal/tools/toolset`) — `RegisterLazy`, `WithTimeout`, `WithMaxConcurrentTools`,
    `WithToolCaching` (`Idempotent && Cacheable`), `WithRetry`, and `*capability.ToolError`.
  - `workflow.Engine` (`internal/workflow`) — `GoroutinesOrchestrator`/`ConcurrentAgent`/`Parallel`/`DAG`,
    `ParallelFailFast`, `ErrEarlyExit`,
    `RunStream` (`WithBufferSize`, `WithFlushInterval`, `WithTextOnly`), and `workflow.BoundedExecutor`.
  - `bank.WorkingMemory` (`internal/bank`) — COW `ForkSession`/`CommitSession`, `SetMaxSessions`, parallel RO recall,
    and pluggable `internal/dbsqlx` backends (`dbsqlx.Open`: `sqlite`, `chromem`, `pgvector`, `memory`).
- **Copies.** A registry that hands out records returns clones: `ProviderSpec.Clone` in
  `internal/provider/registry/model.go` copies its slices, profile map and nested option maps. A value receiver
  alone does not isolate a map or a slice.
- **File names.** One word, no repeated package prefix (`internal/platform/fsx/atomic.go`); keep OS suffixes such as
  `liveness_unix.go`.

## Gotchas

- `io.Reader.Read` may return bytes and an error together, so process the bytes before the error or data is lost.
- Log or return an error, not both, because the same failure is otherwise reported twice.
- `fmt.Errorf` with `%w` and a nil error still returns a non-nil error, so check for nil first.
- A shadowed `err` can leave a named return unchanged, so the caller sees success after a failure.
- Every goroutine needs an owner that cancels and waits for it, because an unowned goroutine leaks.
- Profile before tuning (`claude-code agents review audit --benchmark` / `review run --benchmark`,
  `docs/reference/benchmark.md`), because CPU, block/mutex and `alloc_space` vs `inuse_space` point at different fixes.
- Killing only a child's leader leaves its descendants running; signal the process group.

## Loop

For questions local source and `go doc` cannot answer, use the web-explorer skill (`skills/web-explorer/SKILL.md`);
its search and extraction instructions own the commands.
