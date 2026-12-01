---
name: golang
description: >-
  Go gotchas and design decisions for writing, reviewing and debugging Go code: concurrency, errors, performance,
  tooling and services. Use for Go tasks; not for non-Go code.
metadata:
  paths: "**/*.go"
---

# Go

Load the reference for the task, two at most. Project rules win; in the claude-code harness use
[rules/harness/go.md](../../rules/harness/go.md) for layout, CLI text, tests, lint and dependency API checks.
Verification order: `rules/standards/quality.md` → Verification Order.

| Task | Reference |
| --- | --- |
| Goroutine lifetime, cancellation, contention, allocation, GC | [performance.md](references/performance.md) |
| Error boundaries, cleanup, panics, test traps, benchmarks | [errors-testing.md](references/errors-testing.md) |
| Strings, embedding, construction, refactoring | [style.md](references/style.md) |
| Flags, signals, module resolution, code lookup, observability | [tools.md](references/tools.md) |
| HTTP shutdown, SQL transactions, gRPC streams | [services.md](references/services.md) |

## Gotchas

- `io.Reader.Read` may return bytes and an error together, so process the bytes before the error or data is lost.
- Log or return an error, not both, because the same failure is otherwise reported twice.
- `fmt.Errorf` with `%w` and a nil error still returns a non-nil error, so check for nil first.
- A shadowed `err` can leave a named return unchanged, so the caller sees success after a failure.
- Every goroutine needs an owner that cancels and waits for it, because an unowned goroutine leaks.
- Profile before tuning, because CPU, block/mutex and `alloc_space` vs `inuse_space` point at different fixes.

## Loop

For questions local source and `go doc` cannot answer, use the [web-explorer skill](../web-explorer/SKILL.md);
its search and extraction instructions own the commands.
