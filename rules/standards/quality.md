# Quality and Writing Standards

Language specifics: `rules/software/<lang>/` (Go: `rules/harness/go.md`).

## Rules

1. **Immutability (CRITICAL)** — return a new copy (`update(orig, k, v)`), never mutate in place;
   language-specific idioms win.
2. **Handle every error** — user-friendly in UI code, detailed context server-side, never swallowed.
   Validate external input (user, API, file) at the boundary; fail fast.
3. **Clean breaks in internal code** — rename outright and fix every caller; no aliases or shims.
   Published APIs get a deprecation path.

## Code Quality Checklist

Functions ≤ 50 lines; files ≤ 1200 (tests ≤ 1500); imports ≤ 25; nesting ≤ 4 (use early returns).
No hardcoded values, secrets or debug prints. `rtk make lint` (`claude-code review simplify --fail`) enforces
caps on new Go lines and advises on retired words in added Go JSON tags and flags. Trim comments first.
Vault `COMPLEXITY_GATE=strict|recommended` defaults to `strict`; `recommended` makes `agents diff --check`
report high/cyclomatic complexity once per function as advisory. Other caps still fail.

Caps encourage stable reuse: write once, stress-test, reuse with minimal further tests. Never meet a cap by
adding/splitting files or thin wrappers. Find existing code, fold duplicates, extend the closest function and
remove what reuse makes dead. A new file needs a distinct role. Report file count and net lines; reduce code,
tests and test runtime where possible.

## Comments

**One line, ≤120 chars per section**, in every language, including docstrings. Exempt: provenance/audit blocks,
file-header runbooks and gotcha notes. Cut excess prose; never rewrap it. Paragraphs belong in docs.
Enforced by the same gate; cleanup list: `claude-code review simplify --comments <paths>`.

- Explain only a why, gotcha, unit or invariant the code cannot show; never narrate the next line, name or signature.
- Docstrings: one line (≤ ~80 chars) only when useful; usually none for unexported symbols. Do not list what code shows.
- Shorten verbose comments you pass to one complete sentence that keeps the point.

Performance: same work, no checks dropped, measured before/after (`standing-requirements.md` → R22).

## Writing

Applies to every reply, brief, report, plan, rule, skill and code comment, in any language or repository. It names no
tool or language on purpose: a project's own terms come from that project's files.

| Cut | What |
| --- | --- |
| Hyperbole | Claims no evidence could prove ("flawless", "fully eliminates"). |
| Buzzwords | Terms that hide the mechanism ("leverage", "synergy"). Say what happens. |
| Filler | Words that carry nothing ("essentially", "simply", "it is important to note"). |
| Quality judgments | Praise or scorn of code, a design or a person. State the defect or the property. |
| Paired synonyms | Two adjacent words for one idea ("quick and rapid"). |

A claim about existing or tested behaviour says only what its evidence shows. Every caveat gets exactly one outcome:

| Outcome | When |
| --- | --- |
| drop | No reader could make a decision from it. |
| calibrate | The claim is wider than what was verified: narrow it to the verified scope. |
| relocate | It matters at one step: move it to the step where the reader makes that choice. |
| keep | Evidence backs it. |

## Simplify — the gate behind `skills/simplify`

Apply-gate (assumption before each cut, never-cut list, reuse, thresholds, numbers): `skills/simplify/SKILL.md`.

## Verification Order — lint first, tests once at the final step

1. **Every leaf edit: parse/compile, static lint and IDE diagnostics.** Use `ruff`, `go vet <pkg>`,
   `claude-code agents lint <files>` and `mcp__ide__getDiagnostics`.
2. **Live check:** run every changed runnable verb, endpoint or flow on real input, before any new test.
3. **Main session, every change:** verify changed behavior with a targeted assertion and negative control; a leaf
   runs no test of any shape.
4. **Simplify & Review loop (collector):** run `Skill(simplify)` and the review loop (R28) on the merged diff
   before running package or repo test suites, so review fixes do not re-trigger test runs.
5. **Scoped & final test gate:** run once at the final step (`claude-code agents diff --check --batch` or `worktree
   land <collector>`). The full suite runs once at landing (`testing-guidelines.md` → Several worktrees). Cut test
   runtime without parallel tests or changed assertions; aim <20s per package solo.

`rtk make lint` and `agents diff --check` only check. A leaf checks all its owned files in one static call (`--gates
lint,complexity`), then fixes them with `claude-code agents format --path <files>`. Unflagged `agents diff --check`
runs `go build ./...` and package tests, so reserve it for the collector/final sign-off.
`rtk make format`, `rtk make audit` and `rtk make install` are the main session's; `audit` runs the test suite
(`safety-scan` denies it to agents).
Automatic audits run after land on the lane's rebased HEAD plus landed diff, and at session end on main.

Never silence a checker (`noqa`, `type: ignore`, `pylint: disable`, wrappers); refactor to pass. Only main may
ask the owner for a rare, disproportionate-fix exception; agents never do. Lint gates later steps; keep development
checks to touched packages. IDE diagnostics are independent: never claim clean from CLI lint alone; identify
pre-existing findings. Steps 1, 2, 4 and 5 are prose-enforced; hooks only format at Stop and advise on review.
Report steps run and skipped. Judge the command's own exit code (`set -o pipefail`), never `| tail`.
Live-first and test contracts: `testing-guidelines.md`.

## Completion

Require review (`/code-review`), green scoped checks, manual checks for user-facing changes, current docs/links and
R28's bar (severity: `skills/evaluate-code/references/completion-criteria.md`). Fix bugs, diagnostics and dead code
immediately within the named priority (R25); only owner judgments (R25, R27) wait.

**Review loop (R28):** collect finished lanes without lane reviews; run `claude-code review loop` (default 1 round;
`--mode review`) on the merged diff before the final test gate. The reviewer is another model family and sees only the
diff, the context files and the settled list. Rounds, retry-once-then-`not run`, settle/contest-needs-`file:line`,
churn and the stop decision are kept by the round ledger in Go (`claude-code review round <ledger>`, `review
resolve`), not by this rule. Land with no CRITICAL/HIGH, every MEDIUM fixed and at most 4 LOW open; never park
findings.
A leaf ends with `UNFIXED: none` or `UNFIXED: <item>; <item>`; main fixes or decides immediately without asking
(its recommendation is the decision) and reports only the outcome. `agents ask` adds this goal to writable code
briefs; review-only tasks report findings.

**Broken tests (R29):** repair a wrong test immediately if small, else use a test-repair leaf
(`skills/subagent-workflows/SKILL.md`); send real regressions to the implementer/code-fix leaf.
Main triages collector failures: fix minor causes itself; send real defects with output to the lane/new leaf.
A repair leaf edits the test and runs none; main runs it, then reruns every package touched by repairs/failing lanes.
Never delete or skip tests; queue repairs under heavy concurrent load.
