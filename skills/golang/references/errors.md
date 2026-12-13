# Go Errors

Return, wrap and join errors so the caller keeps the cause and cleanup never hides it. Examples come from
`internal/platform/fsx/atomic.go` and `internal/store/statefile/io.go`.

## Error boundaries

- Log or return an error, not both. Wrap only to add context: the prefix names the operation and the path or id, not
  "failed to" and not the type name. Variable data goes into the message as fields; never put a secret in it.
  Remediation advice belongs at the user boundary, not in the inner layer.
- Export only the sentinels and types callers inspect. `%w` makes the cause part of your API; at a package boundary,
  translate implementation details into your own error. `%v` stops unwrapping but still leaks the original text.
- `io.Reader.Read` can return `n > 0` with a non-nil error: use the bytes first, then handle the error.
- A typed nil pointer stored in an `error` interface is non-nil. Return a literal `nil`, not a nil `*MyErr`.
- `fmt.Errorf("...: %w", nil)` still returns an error value; check for nil before wrapping.
- `errors.Unwrap` follows one cause and does not enter joined or multi-`%w` errors. Use `errors.Is` and `errors.As`,
  which walk the whole tree. Never match on message text.
- `errors.AsType[T]` (Go 1.26) needs `T` to implement `error`; a behavior-only interface still needs `errors.As`.
- Keep sentinels immutable. Capture a stack for an unexpected fault once at its origin, not at every wrap.
- Retry only failures classified as transient, and stop quietly on expected cancellation. Log the final failure once,
  with the attempt count.

## Wrapping with context

`internal/store/statefile/io.go` wraps each failure with the operation and path (`read %q: %w`, `scan %q line %d: %w`)
so the caller can both read the location and test the cause with `errors.Is`. Every returned error is handled:
wrapped, returned, joined or deliberately discarded with a comment saying why. Do not copy an ignored error from
elsewhere as a convention.

- **The caller adds the context.** A utility such as an atomic-write helper returns the raw error; the caller knows
  why it was writing (`storing token cache: %w`). Do not repeat what the error already names: `open /x: permission
  denied` carries its path.
- **Sentinels are `errors.New` package variables**, never `fmt.Errorf`, so `errors.Is` compares them by identity.
- **An unexpected case errors.** A `switch` over a closed set ends in `default: return fmt.Errorf("unknown host type
  %q", h)`; a default that stays silent carries a comment saying why.
- **Quote strings with `%q`** in errors and logs, so an empty value shows as `""` instead of vanishing.

## Deferred cleanup

For a file you write, capture the close error. Join it with the earlier error so cleanup cannot replace it with nil
and the first failure is not lost:

```go
func scan(path string) (err error) {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("scan %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	// ...
}
```

- The deferred function can change the result only through a named result (`err` above); an unnamed return value
  would lose the update. Keep assignments to that name explicit so an inner `:=` does not shadow it.
- `errors.Join` returns nil when every argument is nil, so the pattern is safe on the success path.
- `writeSynced` in `internal/platform/fsx/atomic.go` joins the write, sync and close results for the same reason.
- Use `errors.Is` to recognise a wrapped or joined cause: `WriteAtomic` ignores a removal error that
  `errors.Is(removeErr, os.ErrNotExist)` identifies, and joins any other.
- A read-only handle can use a plain `defer file.Close()`; nothing it reports changes the outcome.
- A scan finishing is not success. Check `scanner.Err()` after the loop, keep the record-size bound
  (`scanner.Buffer`) when changing it, and pass the callback's own error through unchanged.
- One error variable shared by several goroutines races. Collect one error per worker and join after the wait; where
  the first failure should cancel its siblings, `parallel.Map` (`internal/platform/parallel/pool.go`) already does it.

## Panics

- Recover only in a deferred function in the goroutine that panics, and capture the stack there; a parent cannot
  recover a child's panic.
- Convert a panic to an error at a library boundary when callers cannot be expected to handle it. Do not recover and
  carry on after a broken invariant (`runtime.Error`): the state is no longer trustworthy.
- HTTP recovery middleware must re-panic `http.ErrAbortHandler`; that value is the server's own abort signal.
- Expected failures (bad input, I/O) return errors. `Must*` helpers are for package-level constants written in source.

## Translating at a boundary

A service or CLI maps internal causes to what its caller may see: a stable code or status, and safe text. Keep the
detail in the log record or the joined error, not in the client message. At the agent-tool boundary, return
`*capability.ToolError` with canonical codes and classify via `toolset.IsRetryable` / `toolset.IsFatal`
(`docs/reference/core-concepts.md`). See [services.md](services.md) for the HTTP and gRPC forms.
