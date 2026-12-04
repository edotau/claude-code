# Plan: Review loop, static quality checks, benchmarks and safety hooks

Suggested slug: schema-review-quality

Date: 2026-12-04. Snapshot: `/Users/edotau/.claude` codegraph audit.

Status: draft (note: [2026-12-04-rulings.md](2026-12-04-rulings.md) initially left review and safety uncatalogued by
choice; this draft captures what the codegraph shows exists so these ~28,000 LOC fit cleanly into the layered tree
when built, strictly respecting R40 — no new restrictions).

## Context

**Codegraph evidence.** Nearly 9% of the old repository consists of code review, static analysis, benchmark and safety
hook packages:

| Old package | Files | Non-test LOC | Fan-in | Role |
| --- | --- | --- | --- | --- |
| `internal/dev/review/loop` | 16 | 7,734 | 2 | multi-round other-family review orchestrator, ledger, diff sharding, techdebt filing |
| `internal/dev/review/bench` | 11 | 5,099 | 7 | model/hook/routing benchmark harness and regression detection |
| `internal/dev/review/source` | 11 | 3,864 | 6 | source-file complexity checks (50-line funcs, 1200-line files, nesting, comments) |
| `internal/dev/review/diff` | 7 | 2,787 | 2 | diff slicing, hunk extraction, context expansion, patch-id |
| `internal/dev/review/planlint` | 2 | 838 | 2 | plan document structure and reference checker |
| `internal/dev/review/autofix` | 3 | 725 | 1 | automated remediation runner for recorded `Failure` items |
| `internal/dev/goanalyze` | 4 | 1,053 | 1 | custom Go static analyzer binary (`bin/.goanalyze`) |
| `internal/dev/mdlint` | 2 | 554 | 6 | Markdown / frontmatter lint wrapper (`mdsmith`) |
| `internal/hooks/safety` | 13 | 5,329 | 1 | `safety-scan`, intent/protected-path/pyheredoc/suitegate/suppress/rtk hooks |
| `internal/hooks/quality` | 5 | 1,587 | 3 | `review-simplicity`, `review-handback`, `format-stop` hooks |

## 1. Layering and package placement

| Layer (rank) | Package | Owns | Replaces |
| --- | --- | --- | --- |
| `tool` (6) | `tool/analyze` | Go complexity & comment checks (`source`), `goanalyze` passes, `mdlint` wrapper, `planlint` | `dev/review/{source,planlint}`, `dev/goanalyze`, `dev/mdlint` |
| `flow` (9) | `flow/review` | diff slicer (`diff`), review context builder (queries `core/graph.Querier` instead of ad-hoc AST parsing), multi-reviewer round runner (`loop`), lens/rubric loader, `autofix` | `dev/review/{diff,loop,autofix}` |
| `ops` (11) | `ops/bench` | repeatable CLI/hook/routing benchmarks (`benchstat`-compatible output) | `dev/review/bench` |
| `hooks` (10) | `hooks/safety` | data-driven `safety-scan` and existing safety checks (no new restrictions, R40) | `hooks/safety` |
| `hooks` (10) | `hooks/quality` | `review-simplicity`, `review-handback`, `format-stop` | `hooks/quality` |

## 2. Review loop architecture (`flow/review`)

Builds directly on the `Review`, `ReviewRound`, `ReviewerRun`, `Finding`, `ReviewVerdict` and `Resolution` types in
[2026-12-04-schema-orchestration.md](2026-12-04-schema-orchestration.md) §1.8 and the workflow skill shape in
[2026-12-04-schema-workflows.md](2026-12-04-schema-workflows.md):

1. **Context assembly via codegraph:** given `base..head` (or a lane tip), `flow/review` calls
   `core/graph.Querier{op: impact, diff: "base..head", depth: 1}` to attach exact callers, implementers and layer
   violations beside the hunk diff — eliminating duplicate Go parsing.
2. **Sharding large diffs:** splits changed files into dependency-ordered chunks via `core/graph.Querier{op: chunks}`
   when a diff exceeds a reviewer's prompt budget; records `ReviewerRun.shard`.
3. **Fresh context ("Goldfish" reviewers):** every reviewer runs with `context: fresh`, `read_only: true`, and only
   the supplied diff + codegraph impact + rubric (`rubric: lens:<id>` from `lenses.json`).
4. **Other-family diversity (R6 / R28):** picks 2–3 reviewers from model families different from the author's family;
   round 1 includes the `simplify` pass; default 1 round (`--rounds` up to 3 only when asked). If findings stay open
   at or above `bar` (default `MEDIUM`), exits to main for fixes, followed by one `--phase final` verification round.
5. **Strict `not_run` isolation:** a failed or unparsable reviewer is retried once and then recorded `status: not_run`
   (`findings_open: nil`). A round with zero `judged` reviewers produces `ReviewVerdict: unjudged` — never `SHIP`.
6. **Settlement & verdict ref:** findings settle as `fix`, `contest` (requires `cite` file:line), `escalate` (owner),
   `techdebt` (never for missing tests, R39), or `dropped`. On `SHIP`, writes `refs/lanes-review/<patch-id>` via
   `flow/lane/refs`.

## 3. Static quality analyzers (`tool/analyze`)

All checks follow a uniform `Finding{file, line, end_line, rule, severity, message, fixable}` type:

| Checker | Enforces (existing rules only) | Runs as |
| --- | --- | --- |
| `complexity` | functions <= 50 lines, files <= 1200 (tests <= 1500), imports <= 25, nesting <= 4 | `claude-code graph check` / `review simplify` |
| `comments` | one-line comments <= 120 chars explaining why/invariants, not narrating code | `claude-code graph check` / `review simplify --comments` |
| `mdlint` | wraps `bin/mdsmith` for Markdown formatting and link checks | `claude-code agents format` / `make lint` |
| `planlint` | verifies plan frontmatter, task YAML blocks, `after`/`gates` references, `plans/README.md` index sync (report only, exits 0 per `rulings.md`) | `claude-code plan lint` |
| `layercheck` | delegates to `tool/codegraph` `graph check` (report only, exits 0 unless `--exit-code`, D3) | `claude-code graph check` |

## 4. Safety gate removed (owner ruling, 2026-12-04)

Per [2026-12-04-rulings.md](2026-12-04-rulings.md): **"do not copy or include the safety gate."**

- `safety-scan`, `suitegate`, command/path deny-and-ask rules, and all prompt references to them are **permanently
  omitted** from the rebuilt harness. `internal/hooks/` has no `safety` module.
- Output secret masking stays as `internal/hooks/mask` (built on `platform/redact` + `mask.sock`), and shell
  rewriting stays as `internal/hooks/rewrite` (built on `tools/shellwrap`). Neither adds any deny/ask gate.

## 5. Open decisions

- [x] **D1 — Keep `bin/.goanalyze` as a separate slim binary or fold its passes into `tool/codegraph`?**
  **Approved (owner, 2026-12-04):** 3 binaries (`claude-code`, `.hookd`, `.rtkwrap`). Fold Go complexity and comment
  checks into `claude-code graph check` (reusing `codegraph`'s `go/packages` and AST load) and drop `cmd/goanalyze`.
- [ ] **D2 — When is `flow/review` built?**
  (a) Right after `flow/lane` and `run/exec`, before scaling to multi-lane waves. (b) Later, after `ops` and `cli`.
  Recommended: (a) — enables self-hosted `review loop` on every subsequent feature of the rebuild. Answer: —
- [ ] **D3 — `ops/bench` scope.**
  Rebuild only hook p95 and proxy/codegraph micro-benchmarks (R22) once those features land; leave legacy routing
  benchmark fixtures in the old repo. Recommended: yes. Answer: —
