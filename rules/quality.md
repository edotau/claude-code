---
scope: global
---

# Quality and Writing Standards

Code caps, downward layer hygiene, writing calibration, verification order, and review completion rules.

Entries the scan gate enforces or proposes from this file are indexed by id in
[docs/reference/scan.md](../docs/reference/scan.md).

## Rules

1. **Immutability** — return a new value or copy rather than mutating shared inputs in place; follow idiomatic Go value
   semantics and explicit state transitions.
2. **Handle every error** — validate external input (CLI flags, files, network payloads) at the boundary and fail fast
   with actionable context; never discard errors silently.
3. **Clean breaks in internal code** — rename symbols outright and update every caller located via
   `claude-code graph callers`; leave no compatibility shims or deprecated aliases inside `internal/`.

## Code Quality Checklist

Enforce these caps in every Go file:

- **Functions:** `<= 50` lines.
- **Files:** `<= 1200` lines.
- **Imports:** `<= 25` per file.
- **Nesting depth:** `<= 4` levels (prefer guard clauses and early returns).
- **Layering:** imports go strictly downward through `internal/assets/layers.toml`; no blank-import registration of
  local packages; no duplicate package directory names or stdlib-colliding package names.
- **Secrets:** no hardcoded credentials, tokens, or debug dumps; sealed values live in `state/vault-v1.db` and output
  redaction runs through `internal/platform/redact` (`hooks/mask`).

`claude-code graph check` audits layer rules (`upward`, `sideways`, `skip`, `external`, `shape`, `unassigned`, `cycle`,
`blank_import`, `stale_waiver`) and Go quality caps (`func_lines`, `file_lines`, `max_imports`, `max_nesting`,
`comment_len`). Per R40, `claude-code graph check` is report-only and exits 0 unless `--exit-code` is requested. Meet
caps by extracting cohesive helpers and reusing existing packages, never by splitting one sentence across lines or
adding thin wrapper functions.

## Lint

A change is lint clean when each of these reports nothing on the files it touched:

- **Go:** `gofmt -l`, `go vet ./...`, `golangci-lint run ./...` (default linters; `.golangci.yml` holds the one
  exception, `fmt.Fprint*`) and the editor's `gopls` (no error, warning or info). `go fix ./...` applies the
  modernizers `gopls` suggests.
- **Markdown:** `bin/mdsmith check`, plans and `docs/templates/plan.md` included; `bin/mdsmith fix` repairs spacing.
- A `Close` or `Remove` whose error cannot change the outcome is written `defer func() { _ = f.Close() }()`; a row or
  scanner loop ends with a check of `Err()`.

## Comments

Owner, 2026-12-14; scan `stray-comment` denies any other added comment, in every language:

- **Allowed:** one line, `<= 120` characters, directly above the start of a declaration (function, method, type,
  class, recipe, top-level key or section) or as the package/module doc, in the language's doc form (Go `//`, TS/JS
  `//` or `/** */`, `#` in shell, Make and YAML). In Python, module docstrings are one line (`<= 120` chars) and
  `def`/`class` docstrings are either one line (`<= 120` chars) or a one-line summary (`<= 120` chars) followed by
  `Args:` / `Returns:` / `Raises:` entries (`<= 120` chars per line). Never narrate what the code already says.
- **Denied:** comments inside blocks, trailing comments, and unstructured multi-line comment or docstring blocks. Tool
  directives (`//go:build`, `//nolint`, `# noqa`, `eslint-disable`, shebangs) are not comments and stay.
- **Other context** (why a choice was made, invariants, gotchas) goes in `memory/` notes (`pkg:`, `file:`, `sym:`
  links) or `docs/reference/`.
- **Existing comments** stay until their code is touched; an edit removes or moves the ones around what it changes.
  Removing comments is exempt from a sweep's time rule; adding them is not.

## Writing

Applies to every reply, brief, report, plan, rule, skill, and comment.

| Cut | What |
| --- | --- |
| Hyperbole | Claims no evidence could prove ("flawless", "guarantees"). |
| Buzzwords | Vague terms that hide the mechanism ("leverage", "synergy", "seamless"). Say what happens. |
| Filler | Phrases that carry zero signal ("it is important to note", "essentially"). |
| Quality judgments | Praise or scorn of code or designs. State the concrete property or defect. |
| Paired synonyms | Two adjacent words for one concept ("clean and tidy", "fast and rapid"). |

Assign every caveat one outcome:

| Outcome | When |
| --- | --- |
| `drop` | No reader could change a decision from it. |
| `calibrate` | Claim is wider than verified scope; narrow the claim to what was checked. |
| `relocate` | Matters at one specific step; move it to that step. |
| `keep` | Concrete evidence backs it and callers depend on knowing it. |

## Verification Order

Verify every change in this exact order:

1. **Build:** `go build ./...` compiles all packages and binaries cleanly.
2. **Static analysis:** `go vet ./...` passes with zero warnings.
3. **Architecture & quality report:** `claude-code graph check` reports zero unwaived layer or quality-cap violations
   on touched packages.
4. **Surfaces:** `claude-code graph impact --diff <base>..HEAD` ends with one `also verify <name>` row per declared
   surface the change reaches (`docs/reference/codegraph.md` → Surfaces); check its files and run its commands.
5. **Live check:** run every changed CLI verb, MCP tool, proxy route, or workflow on real input and compare against a
   negative control that fails on broken behaviour.
6. **Review:** run single-pass diff review (`claude-code review run` / `docs/reference/review.md`; pass `--benchmark`
   for hot-path regression loops per `docs/reference/benchmark.md`) over the lane diff and resolve findings at or above
   the fix bar before landing.

## Completion

Severity levels (`internal/core/status`):

| Level | Meaning |
| --- | --- |
| `CRITICAL` | Data loss, credential exposure, crash, or state corruption on a normal path. |
| `HIGH` | Wrong behaviour on a normal path, broken error handling, layer or API contract violation. |
| `MEDIUM` | Edge-case defect or code quality cap breach (`func_lines`, `file_lines`, `max_imports`, `max_nesting`, `comment_len`). |
| `LOW` | Style, naming, comment wording, minor nits. |

- **Fix bar** (default `MEDIUM+`): fix every `CRITICAL` and `HIGH` finding, or contest it with an exact `file:line`
  proof when factually wrong (never escalate `CRITICAL` or `HIGH`); fix, contest (`file:line`), or escalate `MEDIUM`;
  `LOW` is optional below the bar.
- **Hand-back:** resolve each finding once; end text-only hand-backs with `UNFIXED: none` or `UNFIXED: <item>; <item>`.
