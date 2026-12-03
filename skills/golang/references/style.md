# Go Style and Design

Apply to the task's code, not an untouched-code sweep. Harness layout, comments and lint:
[languages.md → Go](../../../docs/reference/languages.md#go); scope and naming:
[principles.md](../../../rules/principles.md).

Sections Write less, Version gating, the split signals and the library entry point come from
[spf13/go-skills go](https://github.com/spf13/go-skills/blob/main/go/SKILL.md).

## Write less

Read the code the change touches first, then stop at the first rung that holds:

1. Does it need to exist? "We'll want it later" is not a need.
2. Does the codebase already have it? Search a package over before writing.
3. Does the standard library do it? `net/http` ServeMux over a router, `slog` over a logging module,
   `slices`/`maps`/`cmp` over loops, `errors.Join` over a multi-error module, `math/rand/v2` over an RNG helper.
4. Does the toolchain or platform do it? `//go:embed` over an asset loader, `os.Root` over hand-written path
   confinement ([files.md](files.md)), `sync.OnceValue` over a lazy-init helper, the `tool` directive over a script,
   build tags over a shell wrapper, a `CHECK` constraint or unique index over application code.
5. Is it already in `go.mod`? Use the dependency already paid for; add no module for a few lines.
6. Can it be one line?
7. Otherwise the minimum that works: no interface with one implementation, factory for one product, or config field
   for a value that never changes.

- **Never cut:** validation at a trust boundary, error handling that prevents data loss, security, cleanup (the
  `defer`, the mutex) and anything explicitly requested.
- **Fix the root cause:** search every caller before touching a function; one guard where all callers route through
  beats a guard per call site and fixes the callers the report never named.
- **Name the ceiling:** when the minimal version has a known limit, record it where the limit lives
  (`// whole-table lock; per-key locks if write throughput matters`).

## Version gating

A version-gated feature needs the module's floor to reach it. The floor is the `go` directive in `go.mod`, raised per
file by a `//go:build go1.N` constraint; the installed toolchain does not count. Read `go.mod` instead of guessing.

- Both directions are errors: recommending a feature the floor cannot compile, and calling an older idiom obsolete
  in a module whose floor cannot reach the replacement.
- Never raise the `go` directive to reach a helper: it binds every dependent of the module.
- `stdversion` reports standard library symbols newer than the floor; `go vet` runs it, and `go test` has run a high-confidence
  subset of vet since Go 1.10, and `stdversion` joined that subset in Go 1.27. It covers library symbols only: language features and behavior changes are gated by hand.

| Floor | Feature |
| --- | --- |
| 1.21 | `sync.OnceValue`, `slices`, `maps`, `cmp`, `slog` |
| 1.22 | Per-iteration loop variables (drop `v := v`; still required below), `math/rand/v2` |
| 1.24 | `os.Root`, the `tool` directive |
| 1.25 | `sync.WaitGroup.Go` |
| 1.26 | `new(expr)` for optional pointer fields (below: `v := expr; &v`), `errors.AsType[T]` (below: `errors.As`) |
| 1.27 | `goroutineleak` profile, `strings.CutLast`, `stdversion` in `go test`'s vet subset |

## Naming

- Keep receiver names consistent; boolean predicates use `Is`/`Has`/`Can`; enums have an `Unknown` zero or start at 1.
- Name conditions with three or more operands; leave expensive calls last and inline to preserve short-circuiting.
- Use `net.JoinHostPort` for addresses; string formatting breaks IPv6.

## Strings

Never concatenate inside `WriteString` on `strings.Builder`, `bytes.Buffer` or `bufio.Writer`: write each piece
separately. gopls reports `writestring`; golangci-lint does not. Compile-time constant concatenation is fine.

A file, pipe or socket keeps one write: splitting adds syscalls and permits interleaving. For formatting, use
`fmt.Fprintf(&b, ...)`, not `b.WriteString(fmt.Sprintf(...))`.

## Interfaces and embedding

- The consumer owns the interface. One implementation and no production alternative usually needs no interface;
  test seams belong to [testing-guidelines.md](../../../rules/testing-guidelines.md#a-test-must-guard).
- Assert optional behavior, not a concrete type. In type switches put concrete cases before interfaces that match them.
- A generic body switching on types wants an interface; identical logic across types suits generics.
- Embed only when every promoted method belongs in the outer API. Named fields avoid leaking `Lock`/`Unlock`,
  accidental interface satisfaction and upstream JSON fields. A promoted method's receiver is the inner value;
  shadowing it is not virtual dispatch. An unset embedded interface can satisfy a contract and then panic on use.

## Structs, construction, wiring

- Tag exported serialized fields so renames do not silently change the wire format.
- Constructors enforce invariants or take required dependencies; defaults live in code, not reflection or tags.
- No setup in `init()` or mutable package globals; compile-once values are fine, as are the test seams linked above.
- Prefer positional required inputs, then a config struct for several settings. Functional options suit a published
  API that must grow; inside `internal/` they are usually speculative. Reject invalid options in the constructor.
- Pass specific dependencies, not registries. A constructor opening its own DB or reading env hides a dependency;
  lift it to the composition root. A deep service chain often needs the store directly.

## Package boundaries and layout

For general libraries, public packages live at the module root, private code under `internal/`; `pkg/` enforces
nothing. Keep domain code independent of transport/storage. Break cycles with a consumer interface, then a shared
leaf type or nested `internal/` helper; a mediator is the last resort. Moving a concrete type often moves the cycle.

- Name a package after what it does (`jobs`, `billing`), not its layer (`service`, `repository`); no `utils`,
  `helpers` or `common`. Imports point one way; cycles and upward imports mark a wrong boundary.
- `//go:embed` reads only files inside its own package directory, so templates and assets live beside their handlers.
- Split a package when the seam already shows: a struct or one mutex serving two unrelated concerns, a file whose
  imports divide in two halves, a test that must build the whole program, or I/O beside pure logic. Split by domain,
  never into layers; two packages that always change together are one package.
- Splitting a large type: move the state together with the mutex guarding it, then only the methods touching that
  state. Keep fields unexported behind a constructor; the new package must not know its callers. Tests move with
  the state.
- A library wrapping a stateful resource makes that resource the entry point (`v, err := vault.Open(path)`), with
  domain operations as its methods; no package-level global state, so several instances and tests can coexist.

## Refactoring safely

- Separate structural and behavior changes. For untested behavior follow the live-first and test-scope rules in
  [testing-guidelines.md](../../../rules/testing-guidelines.md).
- Use `gopls rename` for symbol renames; then search tags, templates, reflection, JSON names, docs and help that the
  compiler cannot check. Build-configuration limits: [tools.md](tools.md#code-lookup-gopls-go-doc-pkggodev).
- Internal renames and published API compatibility follow [quality.md](../../../rules/quality.md#rules).

## Modernize — old → new

Use the module's `go` directive, not the installed toolchain, to choose APIs. `modernize`/`go fix` can edit every
matching line in a package; use a mechanical sweep only when requested and inspect its whole diff. JSON v2 rejects
duplicate keys and invalid UTF-8: check real payloads before switching. `omitzero`, unlike `omitempty`, handles structs.

## goanalyze and golangci-lint

Harness lint selection and configuration: [languages.md → Go](../../../docs/reference/languages.md#style-and-lint);
suppression policy: [quality.md](../../../rules/quality.md#verification-order--lint-first-tests-once-at-the-branch-head).
