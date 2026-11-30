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
No hardcoded values, secrets or debug prints. Enforced on new Go lines by `rtk make lint` (`review simplify --fail`,
which also advises on retired words in JSON tags and flags) and `agents diff --check`; vault `COMPLEXITY_GATE`
`strict` (default) or `recommended` (complexity advisory once per function; other caps still fail). Trim comments first.

Meet a cap by reuse, never by adding or splitting files or thin wrappers: find existing code, fold duplicates, extend
the closest function and remove what reuse makes dead; a new file needs a distinct role. Write once, stress-test,
reuse with minimal further tests. Report file count and net lines; reduce code, tests and test runtime where possible.

## Comments

**One line, ≤120 chars per section**, in every language, including docstrings. Exempt: provenance/audit blocks,
file-header runbooks and gotcha notes. Cut excess prose; never rewrap it. Paragraphs belong in docs.
Enforced by the same gate; cleanup list: `claude-code review simplify --comments <paths>`.

- Explain only a why, gotcha, unit or invariant the code cannot show; never narrate the next line, name or signature.
- Docstrings: one line (≤ ~80 chars) only when useful; usually none for unexported symbols. Do not list what code shows.
- Shorten verbose comments you pass to one complete sentence that keeps the point.

## Writing

Applies to every reply, brief, report, plan, rule, skill and code comment, in any language or repository.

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

## Verification Order — lint first, tests once at the branch head

1. **Every leaf edit: parse/compile, static lint and IDE diagnostics.** Use `ruff`, `go vet <pkg>`,
   `claude-code agents lint <files>`, and `mcp__ide__getDiagnostics` when the host exposes it (else report IDE
   diagnostics unavailable; static lint is separate evidence).
2. **Live check:** run every changed runnable verb, endpoint or flow on real input, before any new test.
3. **Test rule:** the main session verifies changed behavior with a targeted assertion and negative control, and may
   run narrowed tests (named targets or files) in a collector about to land (D26). A dispatched leaf runs no test of
   any shape and writes none (`safety-scan` rewrites supported Claude leaf test commands to static lint and denies
   other leaf test commands; neither is a test execution); whole-suite runs stay the main session's.
4. **Simplify and review (each lane):** after build, vet and lint, the review loop (R28, below) runs on the lane's diff;
   its round 1 includes the simplify stage, so there is no separate `Skill(simplify)` pass. Fix what it finds before the
   lane lands, so review fixes never re-trigger test runs.
5. **Lane gate, then head test:** `worktree land` runs its changed-package gate, then queues one head run over the
   combined changes and direct importers (`testing-guidelines.md` → Head test); the full build and `make audit` run
   before a push. Cut test runtime without parallel tests or changed assertions; aim <20s per package solo.

`rtk make lint` and `agents diff --check` only check. A leaf checks its owned files in one static call (`--gates
lint,complexity`), then fixes them with `claude-code agents format --path <files>`; unflagged `agents diff --check` runs
`go build ./...` and package tests (head test run only). `make format`, `audit` and `install` are the main session's
(`safety-scan` denies agents `audit`). Audits run automatically after land on the lane's rebased HEAD plus landed
diff, and at session end on main.

Never silence a checker (`noqa`, `type: ignore`, `pylint: disable`, wrappers); refactor to pass (`safety-scan` asks in
main and denies agents). Only main may ask the owner for a rare, disproportionate-fix exception; agents never do. Lint
gates later steps; keep development checks to touched packages. IDE diagnostics are independent when exposed: never
claim an IDE check from CLI lint alone; identify pre-existing findings. Steps 1, 2 and 4 are prose-enforced.
`safety-scan` blocks or rewrites agent test runs to `claude-code agents lint`, adds static gates to gate-less
`agents diff --check` or blocks it, and blocks `agents lint --recursive`; other hooks format at Stop and advise on
review.
Report steps run and skipped. Judge the command's own exit code (`set -o pipefail`), never `| tail`.
Live-first and test contracts: `testing-guidelines.md`.

## Completion

Require review (`claude-code review loop` on the diff; `/code-review` only as the in-session fresh-context pass), green
scoped checks, manual checks for user-facing changes, current docs/links and R28's bar (levels and bar below). Fix bugs,
diagnostics and dead code at once (R25); only owner judgments (R25, R27) wait.

**Severity levels (the one home; code: `internal/platform/severity`):**

| Level | Meaning |
| --- | --- |
| CRITICAL | Data loss, security hole, crash or corruption on a normal path. |
| HIGH | Wrong behaviour on a normal path, broken error handling, API misuse. |
| MEDIUM | Wrong only on an edge case, a missing guard test for risky logic, a quality-cap breach. |
| LOW | Style, naming, comments, nits. |

**Fix bar** (`review loop --fix`, header `Fix:`; default `MEDIUM+`, others `CRITICAL`, `HIGH+`, `all`): clean means no
open MEDIUM+. CRITICAL and HIGH are fixed, or contested with a `file:line` cite only when factually wrong (never
escalated or filed as techdebt); MEDIUM is fixed, contested or escalated. LOW cleanup is optional: a left LOW stays
open below the bar (`--fix all` puts LOW at the bar), never blocks there, is listed in the report, and main may file
it as techdebt (owner, 2026-11-29). When a round leaves LOWs, the fixing session may ask the owner once, in one line
listing them, only if the owner typed a prompt in the last 10 minutes; the loop never waits, and an idle owner means
the LOWs stay open. Aliases parse only (`p1`, `important`, `warn`, `nit`); output is upper-case.

**Review loop (R28):** each lane runs `claude-code review loop` (`--mode review`) on its own diff in its lane gate,
before landing.

- **Rounds:** 1 to 3 (`--rounds`, default and cap 3), stopping at the first clean round. After each round that is not
  clean the fixer re-reads every open finding and fixes or contests it (cite) before the next round; in a linked lane
  the loop commits that pass's own edits (`fix(review): round N fixes`), never earlier dirt. Each round has 2
  reviewers of other model families than the fixer, run at once, 3 when the diff spans 4+ Go packages or touches the
  safety hooks or settings; Go merges their findings. Round 1 runs the simplify stage to completion first
  (`skills/simplify/SKILL.md`), then the reviewers read the simplified tree. A reviewer sees only the diff, the context
  files and the settled list.
- **Stops:** `clean`; `redesign` (MEDIUM+ still open after round 3); `churn` or `high-repeat` (the ledger's repeat
  checks). A finding that returns after a fix means the mechanism is wrong: rewrite it, do not patch again. At
  `redesign` the loop prints one `Plan` leaf command; the owning session decides from its recommendation and logs
  `DECISION:` (owner, 2026-11-29).
- **Self loop, then final round:** after a redesign, `--phase self` reviews with the fixer's own family (one reviewer,
  lower trust), up to 3 rounds; open MEDIUM+ after round 3 is a `handover`: main resolves each with `review resolve
  <ledger> <id> fix|contest|techdebt`. The last review is one other-family round, `--phase final`, on the current tree
  with no fix pass; a finding there (stop `final`) re-enters the self loop. `worktree land` reads the ledger's phase:
  open MEDIUM+ after a self phase holds the land, otherwise it runs the final round itself.
- **Land bar:** `worktree land` refuses unless the ledger stopped clean on the lane's current change with no open
  MEDIUM+ (`--no-verify` skips it). Lanes merged into a collector (`worktree collapse`, `land --drain`, a staged
  batch) get one review, on the collector's combined patch, not one per child lane.
- **Leftovers:** a finding left after the loop is fixed, contested with a `file:line` cite, or filed by main with
  `review resolve <ledger> <id> techdebt`; the loop never files techdebt itself, and a test gap is dropped (R39).
  Every finding at or above the bar is resolved this way; never park findings.
  A finding that proposes a new restriction is dropped (R40).
  Rounds,
  retry-once-then-`not run`, settle/contest-needs-`file:line`, churn and the stop decision are kept by the round
  ledger in Go (`claude-code review round <ledger>`, `review resolve`), not by this rule (owner, 2026-11-29).

A leaf returns using the host's selected transport (`internal/assets/brief/brief.tmpl`, which carries or renders the
`UNFIXED:` summary; review-only tasks report findings); main fixes or decides immediately without asking (its
recommendation is the decision) and reports only the outcome.

**Broken tests (R29):** repair a wrong test immediately if small, else use a test-repair leaf
(`skills/subagent-workflows/SKILL.md`); send real regressions to the implementer/code-fix leaf.
Main triages head test failures: fix minor causes itself; send real defects with output to the author or a new
leaf; fixes land as new commits on the head.
A repair leaf edits the test and runs none; main runs it, then reruns every package touched by repairs/failing lanes.
Never delete or skip tests; queue repairs under heavy concurrent load.
