---
when: writing, reviewing or testing Go, Python or TypeScript code
scope: global
---
# Language conventions

One section per language. Each section's globs live in `rules/manifest.json` → `overrides` → this file → `sections`:
the guidance hook injects only the section whose globs match the edited file, never by prompt words. Shared rules: always-on
`rules/*.md`.

## Go

These conventions for `github.com/edotau/claude-code` override the general golang skill; the always-on `rules/` files
still apply.
Generic Go detail, read when a step needs it: `skills/golang/references/style.md`, `errors-testing.md`,
`performance.md`, `services.md`, `tools.md`, `files.md` (file moves, untrusted paths), `spec-review.md` (design review).

### Layout and placement

- `cmd/claude-code/main.go` wires and exits; logic lives in `internal/<area>/`.
- `internal/cli` owns the command table, menu, dispatch, flags and output. A verb is `cmd<Verb>` in its area's
  CLI file or a table entry into its package; small verbs share a file.
- `internal/` groups packages into 11 domains: `agent`, `assets`, `cli`, `dev`, `driver`, `hooks`, `memory`,
  `platform`, `proxy`, `remote`, `routing`. Box each external SDK in one package under `driver/` or its domain.
- Shared helpers live under their domain (`internal/platform/httpx`, `internal/remote/egress`), not flat at
  `internal/` root; one area's private helper nests under it.
- **Layout is memory:** one concept has one name across command/package, settings/type/table/vault/configure,
  and package/techdebt/memory area. Fix a name/place mismatch instead of recording it in memory; mirroring is a guide.
- Scratch writers use `state/harness/<area>/` or the git dir, never a repo root; ignoring the file is not a fix.
- `state/vault.db`: untracked secrets; `state/certs/`: CA bundles; `state/harness/<owner>/`: schema-versioned state
  migrated on read; `state/harness/backups/`: plaintext backups via `paths.Backup`. Doctor reports formats.
- Outside state: machine-wide `/tmp/claude-code-bench-<uid>` lock, `$TMPDIR/claude-code-verify` trees,
  `~/.claude/run/clip.sock`, bin, plans, memory, settings and vendor homes.
- `docs/templates/` indexes embedded templates. Rootless Linux installs Tailscale static binaries without its daemon.
- Mods (`CLAUDE.md` → Where things live) build with `tsc -p mods/<name>`; codemode adds `/codemode on|off|status`.
  `agents-band` (agent rows above the prompt) loads with every launch (`launchMods`); `agents-chat` (`/chat`, `/room`,
  `ctrl+x b`) loads via `CLAUDE_CODE_PLUGIN_DIRS`.
- No DI container, cobra or viper: wire explicitly in `Run`; parse config in the area's package.

### CLI and TUI text

Terminal help and TUI rows stay on one line, ≤80 characters including the label; clip wider rows
(`...` in help, `…` in menus). Piped help keeps full text, wrapping only at a hanging description indent.

- Lead with the action and the fact needed to choose; cut filler and chained clauses.
- One width test per menu table, using the real renderer.
- Help uses `helptext.Page`, `helptext.NewFlagSet` and `helptext.Parse`; FLAGS rows come from the FlagSet.

### Tests

- `foo.go` has one `foo_test.go` (benchmarks, fuzz, examples), ordered by subject; `TestMain` goes in the main source's
  test file; merge a source with 0–1 tests and no distinct role into its sibling. `review simplify --fail` enforces
  the rest (internal package, matching source, no build tags, `_regression_test.go` for 2+ only; exemptions
  `testLayoutExempt`).
- Fix test import cycles in production code with a `SwapX`/`StubX` seam or a shared package.
  Register importer fixture rows in `TestMain`; missing rows fail.
- Put `go test -c`, CPU/memory profiles and the test binary under scratch paths, using `-o`; never in the repo.
- Use portable calls and runtime OS skips so Windows vet compiles. Shrink production timeouts through package vars
  with proportional bounds. Seams, mocks and speed: `rules/testing-guidelines.md` → A test must guard.

### Style and lint

- `claude-code review lint ./internal/<pkg>/...` runs goanalyze on packages; a repo with its own
  `.golangci.yml` gets golangci-lint, new issues since main.
- Godoc follows `rules/quality.md` → Comments; `Deprecated:` paragraphs are exempt.
  Package narrative belongs in README/docs, not `doc.go`.
- `goanalyze` (`internal/dev/goanalyze`, `bin/.goanalyze`) is this repo's lint and formatter: the analyzers and
  exclusions in `analyzers.go` and `filters.go` (including `modernize`, `gocognit` over 30) plus a gofmt/goimports
  check; `make format` runs `goanalyze -fix`. This repo has no `.golangci.yml`; a repo that ships one keeps
  golangci-lint. `claude-code review simplify --fail` enforces quality caps and test-file layout.
- Process-global env/cwd changes go through `internal/platform/proc`; direct calls are allowed only there, in
  `internal/platform/hosttest` and tests. Per-run values use `proc.WithValues`/`agent.RunValues`.
- **Program code:** program-parsed output stays bare in Go `exec`, Makefiles, hooks, CI and scripts.
  Model-read output in Go uses `rtkwrap.ForModel` (`internal/platform/rtkwrap/form.go`), never hard-coded `rtk`;
  it falls back to bare commands in code mode, without rtk or on a veto.
- CLI lint does not include gopls checks such as `writestring`; also check editor diagnostics.
- Verify dependency APIs with `go doc <pkg>.<Sym>` or the module cache, never memory.
- Follow `quality.md` → Verification Order and `standing-requirements.md` R16/R23 for test scope.
  Check portability with `GOOS=linux rtk go build ./...` and `GOOS=windows go vet ./...`.

## Python

Extends `rules/quality.md`.

- Use ruff (`ruff check --fix`, `ruff format`, 120 columns); annotate every function signature.
  Prefer `@dataclass(frozen=True)` or `typing.NamedTuple`.
- Delete commented-out code; keep gotcha constraints, drop their history. Logger and exception strings are code,
  not comments to trim.
- Docstrings: one-line description, then `Args:` and `Return:`, nothing else. This shape is exempt from the cap;
  keep every argument entry. Never add `Raises:`.

### Naming — No Leading Underscore

Never prefix functions, constants, module-level names or variables with `_`; control exports with `__all__`.
Ask before using a leading underscore to resolve a public API name collision.

### Optional Deps and TYPE_CHECKING Names

- Names imported under `if TYPE_CHECKING:` are annotation-only; quote runtime `cast()` types: `cast("V1Secret", ...)`.
- An absent-SDK stub variable's `module.Attr` is not a type expression; import the type.
- Restrict type-name replacements to annotations, then search `Name(` constructor calls before testing.

### Never Mutate `os.environ` to Steer a Library

Pop-and-restore changes process-global state visible to sibling threads and xdist workers.

- Read the library's precedence; prefer explicit constructor host, credentials or auth type over ambient env.
- Otherwise pass a scrubbed copy to the child: `env = {k: v for k, v in os.environ.items() if k not in NAMES}`.
  In shell use `env -u VAR cmd`, never bare `unset` in a sourced file.
- Search each candidate first; list only variables the project sets.

### Python tests

Extends `rules/testing-guidelines.md`.

- Run scoped: `.venv/bin/python -m pytest <path> -x -v`, `-k '<name>'`, or a tier from `pytest.ini` (`-m unit`).
  Use the repo's test targets; full suites follow `quality.md` → Verification Order.
- Confirm the test imports its subject; patch where used: `@patch("consumer.module.func", autospec=True)`.
- Stub cloud sessions (`session=MagicMock()`) or inject clients; default credential chains can reach the network.
- Only when asked, audit network calls with a conftest plugin recording `socket.connect`/`getaddrinfo`
  per `item.nodeid` (loopback allowed); it cannot see subprocess traffic.

### Python endpoints and contracts

- Find routes in code (`router.register`, `path(`, FastAPI decorators); assert the serializer's contract.
- One spanning test per endpoint, covering only its branches: 401 missing/bad token, 403/404 role/non-owner,
  400 missing/wrong-type/null required fields, never 500 on free text; required keys present, sensitive keys absent.
- DRF: in-process `APIClient`, `force_authenticate`, `@pytest.mark.django_db`, factories, no fixed IDs.
  Use `httpx` only for cross-service/deployed checks; throttle tests last and serial.
- Data jobs: assert columns, dtypes, empty/malformed input; stub the warehouse, mark live calls `integration`.

## TypeScript

Extends `rules/quality.md`.

- Keep `strict`; use `unknown` and narrow, never `any`. Non-null `!` needs a proof comment.
  No `@ts-ignore`; `@ts-expect-error` needs a reason and the main-session exception (`safety-scan` rule 4 refuses
  both in agents).
- Validate API, localStorage and URL input with the repo's schema library or a type guard; never cast unparsed data.
- Prefer type unions and readonly data; mutate Redux state only in a reducer's Immer draft.
- React effects synchronize with external systems; keep all dependencies the lint rule requires.
- No default-export barrels hiding cycles; follow repo aliases and import order.
- Use repo Prettier/ESLint config; `--max-warnings 0` makes warnings fail.

### TypeScript tests

Extends `rules/testing-guidelines.md`.

- Read `package.json` scripts and use the repo's runner; never install a test tool for one run.
- Scope checks: `npx tsc --noEmit -p <tsconfig>` (not one file), `npx eslint <files>`,
  `npx vitest run <path> [-t "<name>"]`. Full suite: `quality.md` → Verification Order.
- Cypress/Playwright E2E builds and serves the whole app: owner-approved wrap-up only.
- Mock the network boundary (MSW or RTK Query endpoint), not the tested hook; reset handlers per test.
- Regenerate clients (`rtk-query-codegen`, OpenAPI), never hand-edit.
- Prefer explicit assertions; snapshots need a reason in the test name.
