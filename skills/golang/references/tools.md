# Go Tools: CLIs, Modules, Checks, Observability

## Checks in this repository

Run them on the packages you changed; name the package rather than the whole module.

| Command | Reports |
| --- | --- |
| `go build ./internal/<pkg>` | Compile errors |
| `go vet ./internal/<pkg>` | Suspicious constructs, including standard-library symbols newer than the `go` floor |
| `go test -race ./internal/<pkg>` | Race-checked unit/integrity tests (`make test` runs across all packages) |
| `go test -bench=. -benchmem ./internal/<pkg>` | Throughput and allocation benchmarks (`make bench` runs `flow/workflow`, `tools/toolset`, `bank`) |
| `gofmt -l <dir>` | Files whose formatting differs; prints names only |
| `claude-code graph check` | Layer violations (`internal/assets/layers.toml`) and the static quality labels |
| `claude-code graph cycles` | Dependency cycles (`--level package\|dir\|layer\|symbol`) |
| `claude-code graph dependents <pkg>` | What imports a package, before you change its contract |
| `claude-code graph impact <path>` | Blast radius of a path; `--diff <rev>` scopes by revision |

`make docs WHAT=graph` runs the graph report across the checkout and `make vet` runs `go vet` over every package; both
report and change nothing. A clean `graph check` and `go vet` do not show behavior is right: run the changed command
or flow on real input, including a failing input.

## CLI shape: a `run` that takes its streams

`main` owns the process exit; `run` takes the arguments and the output streams and returns an error. `os.Exit` skips
deferred calls, so call it once, in `main`, after everything has unwound. Verbs in this repository are built by
constructors and passed to `NewApp` (`internal/cli/root.go`), each parsing its own flags.

### `flag` gotchas

- Use a fresh `flag.FlagSet` with `ContinueOnError`; the global flag state leaks across calls and exits on error.
- Parsing stops at the first positional argument. A boolean takes `-v=false`, not `-v false`. `FlagSet.Visit`
  distinguishes a flag that is absent from one set to its zero value.
- Each verb has its own flag set. Global flags go before the verb; do not accept them in two positions.

### Signals and cancellation

`signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)` (as in `internal/gateway/proxy.go`) returns a context and a
`stop`. Call `stop` once the context is cancelled so a second Ctrl-C terminates a stuck process. Shutdown work needs a
fresh bounded context, not the cancelled signal context ([services.md](services.md#graceful-shutdown)).

### Version

Prefer `debug.ReadBuildInfo` to injected version strings. The linker's `-X` only sets a package-level string variable;
use it for metadata the toolchain cannot derive, not for a constant, and not with an unchecked symbol path.

## Modules and dependencies

- Upgrade the named module, not every dependency. Do not raise the `go` directive as a side effect: `toolchain` picks
  the preferred toolchain, while `go` sets the minimum for consumers. `GOTOOLCHAIN=local` disables auto-download.
- Tool directives share the application's dependency graph. Isolate tools in a separate module only when their
  requirements force unwanted application upgrades.
- A dependency's `replace` is invisible to consumers; do not publish a library that carries a local-path replace.
- A workspace can hide standalone-module failures: build with `GOWORK=off`. Keep a local `go.work` untracked.
- A reachable standard-library vulnerability needs a toolchain update, not a module bump. `govulncheck` can inspect
  built binaries as well as source.
- A new third-party module needs a reason: look for a standard-library form first ([style.md](style.md#write-less)).
  The `platform` and `core` layers use the standard library only.

## Code lookup: gopls, go doc, the graph

`gopls` gives references, rename and call hierarchy; `go doc <pkg>.<Symbol>` or the module source gives an API's
contract. `claude-code graph symbol <name>`, `callers` and `callees` answer the same questions from the repository
index; `graph sync` refreshes it. `gopls` follows the queried file's build configuration: repeat a lookup under the
relevant `GOOS` and `-tags` to see the other platform files (`*_unix.go` against `*_other.go`).

## Observability

- A library accepts the caller's logger and configures no sink. Use constant messages with structured attributes, and
  `LogValue` for type-level redaction. Do not format arguments before a log call that may be disabled.
- Adopt OpenTelemetry when traces have a collector. `RecordError` alone does not set the error status; set both, keep
  attributes low-cardinality, and flush the provider on shutdown.
- `net/http/pprof` and `expvar` register on `http.DefaultServeMux` at import: expose that mux only on a loopback or
  authenticated admin listener. Mutex and block profiles need sampling enabled. `trace.NewFlightRecorder` keeps recent
  trace history for incident dumps. Profile selection: [performance.md](performance.md#measure-first).
