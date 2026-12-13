# Go Style and Design

Apply to the task's code, not to an untouched-code sweep. Scope and naming rules: `rules/principles.md`; size caps:
`rules/quality.md`.

## Write less

Read the code the change touches first, then stop at the first rung that holds:

1. Does it need to exist? "We will want it later" is not a need.
2. Does the codebase already have it? Search the package and its neighbours before writing
   (`claude-code graph symbol <name>` resolves a name; `git grep -n` finds text).
3. Does the standard library do it? `net/http` `ServeMux` over a router, `log/slog` over a logging module,
   `slices`/`maps`/`cmp` over hand loops, `errors.Join` over a multi-error module, `math/rand/v2` over an RNG helper.
4. Does the toolchain or platform do it? `//go:embed` over an asset loader, `os.Root` over hand-written path
   confinement ([files.md](files.md)), `sync.OnceValue` over a lazy-init helper, the `tool` directive over a script,
   build tags over a shell wrapper, a `CHECK` constraint or unique index over application code.
5. Is it already in `go.mod`? Use the dependency already paid for; add no module for a few lines.
6. Can it be one line?
7. Otherwise write the minimum that works: no interface with one implementation, no factory for one product, no
   config field for a value that never changes.

- **Never cut:** validation at a trust boundary, error handling that prevents data loss, security, cleanup (the
  `defer`, the unlock) and anything explicitly requested.
- **Fix the root cause:** search every caller before touching a function (`claude-code graph callers <symbol>`). One
  guard where all callers route through beats a guard per call site, and it fixes callers the report never named.
- **Name the ceiling:** when the minimal version has a known limit, record it where the limit lives
  (`// whole-table lock; per-key locks if write throughput matters`).

## Version gating

A version-gated feature needs the module's floor to reach it. The floor is the `go` directive in `go.mod`, raised per
file by a `//go:build go1.N` constraint; the installed toolchain does not count. Read `go.mod` instead of guessing.

- Both directions are errors: recommending a feature the floor cannot compile, and calling an older idiom obsolete in
  a module whose floor cannot reach its replacement.
- Never raise the `go` directive to reach a helper: it binds every dependent of the module.
- `go vet` runs the `stdversion` analyzer, which reports standard-library symbols newer than the floor. It covers
  library symbols only; language features and behavior changes are gated by hand.

| Floor | Feature |
| --- | --- |
| 1.21 | `sync.OnceValue`, `slices`, `maps`, `cmp`, `log/slog` |
| 1.22 | Per-iteration loop variables (drop `v := v`; still required below), `math/rand/v2` |
| 1.24 | `os.Root`, the `tool` directive |
| 1.25 | `sync.WaitGroup.Go` |
| 1.26 | `new(expr)` for optional pointer fields (below: `v := expr; &v`), `errors.AsType[T]` (below: `errors.As`) |
| 1.27 | `goroutineleak` profile, `strings.CutLast` |

## Naming

- Keep receiver names consistent within a type. Boolean predicates read as `Is`, `Has` or `Can`. An enum has an
  `Unknown` zero value or starts at 1, so an unset field is distinguishable.
- Name a condition with three or more operands. Keep expensive calls last, inline, so short-circuiting still skips
  them.
- Use `net.JoinHostPort` for addresses; string formatting breaks IPv6.
- File names are one word without the package prefix (`internal/platform/fsx/atomic.go`); keep necessary suffixes
  such as `_unix.go` and `_other.go`.

## Strings

Never concatenate inside `WriteString` on a `strings.Builder`, `bytes.Buffer` or `bufio.Writer`: write each piece
separately. `gopls` reports `writestring`. Constant concatenation at compile time is fine.

A file, pipe or socket keeps one write: splitting adds syscalls and permits interleaving with other writers. To
format, use `fmt.Fprintf(&b, ...)`, not `b.WriteString(fmt.Sprintf(...))`.

## Interfaces and embedding

- The consumer owns the interface. One implementation and no production alternative usually means no interface.
- Assert optional behavior (`if c, ok := v.(io.Closer)`), not a concrete type. In a type switch put concrete cases
  before interfaces that also match them.
- A generic body that switches on its type parameter wants an interface instead; identical logic across types suits
  generics.
- Embed only when every promoted method belongs in the outer API. A named field avoids leaking `Lock`/`Unlock`,
  accidental interface satisfaction and upstream JSON fields. A promoted method's receiver is the inner value, so
  shadowing it is not virtual dispatch. An unset embedded interface satisfies a contract and then panics on use.

## Structs, construction, wiring

- Tag exported serialized fields so renaming a field does not silently change the wire format.
- Constructors enforce invariants or take required dependencies. Defaults live in code, not in reflection or tags.
- No setup in `init()` and no mutable package globals; compile-once values are fine.
- Prefer positional required inputs, then a config struct once there are several settings. Functional options suit a
  published API that must grow; inside `internal/` they are usually speculative. Reject invalid options in the
  constructor.
- Pass specific dependencies, not registries. A constructor that opens its own database or reads the environment hides
  a dependency; lift it to the composition root. In this repository that root is `DefaultApp` in
  `internal/cli/root.go`, which hands `NewApp` its verbs, and `NewGraphVerb` in `internal/cli/graph.go` receives its
  `GraphBackend` the same way.
- A deep service chain often needs the store directly rather than another wrapper.
- **The zero value is the default.** Name a boolean for the special case (`DisableRetries`, not `EnableRetries`) so
  an unset field takes the normal path, and comment the rationale beside each default timeout, retry budget or TTL.
- **Long-running calls return a waiter**, not a blocking call with options: a value holding the new id with `Get()`
  and `GetWithTimeout(d)`, so the caller can record the id, pick the bound, or not wait at all.
  `databricks-sdk-go` moved from `CreateAndWait(..., retries.Timeout(d))` to `Clusters.Create` returning
  `*WaitGetClusterRunning`.

## Package boundaries and layout

Public packages of a general library live at the module root and private code under `internal/`; `pkg/` enforces
nothing. Keep domain code independent of transport and storage. Break a cycle with a consumer-side interface, then a
shared leaf type or a nested `internal/` helper; a mediator is the last resort. Moving a concrete type often only
moves the cycle.

- Name a package after what it does (`jobs`, `billing`), not its layer (`service`, `repository`); no `utils`,
  `helpers` or `common`. Imports point one way; a cycle or an upward import marks a wrong boundary. Here the direction
  is `internal/assets/layers.toml`, checked by `claude-code graph check`; `core` is `within = "free"`, so core
  packages may import each other, and no other layer gets that exception.
- `//go:embed` reads only files inside its own package directory, so templates and assets sit beside their users.
- Split a package when the seam already shows: a struct or one mutex serving two unrelated concerns, a file whose
  imports divide into two halves, or I/O beside pure logic. Split by domain, never into layers; two packages that
  always change together are one package.
- Splitting a large type: move the state together with the mutex guarding it, then only the methods touching that
  state. Keep fields unexported behind a constructor; the new package must not know its callers.
- A library wrapping a stateful resource makes the resource the entry point (`v, err := vault.Open(path)`) with
  domain operations as its methods, and keeps no package-level state, so several instances can coexist.

## Refactoring safely

- Separate structural changes from behavior changes, and show before and after behavior on real input.
- Use `gopls rename` for symbol renames, then search tags, templates, reflection, JSON names, docs and help text that
  the compiler cannot check. `claude-code graph callers` and `graph impact` list what a rename touches in the graph.
- Internal renames are clean breaks: change every caller in the same change, with no alias or shim
  (`rules/quality.md`). A published API needs a deprecation path.

## Modernize - old to new

Choose APIs from the module's `go` directive, not from the installed toolchain. `go fix` can edit every matching line
in a package; run such a sweep only when asked and read its whole diff. JSON v2 rejects duplicate keys and invalid
UTF-8, so check real payloads before switching. `omitzero`, unlike `omitempty`, handles structs.

## Static analysis

The checks this repository has are `go vet`, `gofmt -l` and `claude-code graph check`
([tools.md](tools.md#checks-in-this-repository)).
