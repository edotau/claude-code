# Quality and Writing Standards

Language specifics: `docs/reference/languages.md` (one section per language, injected by path).

## Rules

1. **Immutability (CRITICAL)** — return a new copy (`update(orig, k, v)`), never mutate in place;
   language-specific idioms win.
2. **Handle every error** — user-friendly in UI code, detailed context server-side, never swallowed.
   Validate external input (user, API, file) at the boundary; fail fast.
3. **Clean breaks in internal code** — rename outright and fix every caller; no aliases or shims.
   Published APIs get a deprecation path.

## Code Quality Checklist

Functions ≤ 50 lines; files ≤ 1200 (tests ≤ 1500); imports ≤ 25; nesting ≤ 4 (early returns). No hardcoded secrets or
debug prints. Enforced by `rtk make lint` (`review simplify --fail`) and `agents diff --check`; vault `COMPLEXITY_GATE`
`strict` (default) or `recommended`. Meet caps by reuse and folding duplicates, never thin wrappers; report file count
and net lines.

## Comments

**One line, ≤120 chars per section** (including docstrings; exempt: provenance blocks, file-header runbooks, gotchas).
Explain only why, gotchas, units or invariants — never narrate code (`claude-code review simplify --comments <paths>`).

## Writing

Applies to every reply, brief, report, plan, rule, skill and code comment, in any language or repository.

| Cut | What |
| --- | --- |
| Hyperbole | Claims no evidence could prove ("flawless", "fully eliminates"). |
| Buzzwords | Terms that hide the mechanism ("leverage", "synergy"). Say what happens. |
| Filler | Words that carry nothing ("essentially", "simply", "it is important to note"). |
| Quality judgments | Praise or scorn of code, a design or a person. State the defect or the property. |
| Paired synonyms | Two adjacent words for one idea ("quick and rapid"). |

Claims state only what evidence proves; assign every caveat one outcome:

| Outcome | When |
| --- | --- |
| drop | No reader could make a decision from it. |
| calibrate | Claim is wider than verified scope; narrow to what was checked. |
| relocate | Matters at one decision point; move to that step. |
| keep | Evidence backs it. |

## Verification Order — lint first, tests once at the branch head

1. **Static lint & IDE diagnostics:** `ruff`, `go vet <pkg>`, `claude-code agents lint <files>`, and
   `mcp__ide__getDiagnostics` when exposed.
2. **Live check:** exercise every changed runnable verb, endpoint or flow on real input before any new test.
3. **Test rule:** main verifies changed behavior (and may run narrowed tests in a collector, D26). Dispatched leaves
   run no test of any shape and write none (`safety-scan` rewrites/denies leaf test commands).
4. **Simplify and review (each lane):** `claude-code review loop` (R28) runs on the lane diff; round 1 runs simplify.
5. **Lane gate, then land test:** lane-land readiness is build + vet; `worktree land` runs one uncached test over
   changed packages + importers before the fast-forward (`testing-guidelines.md` → Land test);
   full build + `make audit` before push; aim <20s/pkg.

Full static-check, suppression, guard and exit-code rules: `skills/problem-solving/references/verify.md` → Static
checks and guard rules. Live-first and test contracts: `testing-guidelines.md`.

## Completion

Require `claude-code review loop` (or `/code-review` in-session), green scoped checks, manual user-facing checks,
current docs/links and R28's bar. Fix bugs, diagnostics and dead code now (R25); only owner judgments wait.

**Severity levels (the one home; code: `internal/platform/severity`):**

| Level | Meaning |
| --- | --- |
| CRITICAL | Data loss, security hole, crash or corruption on a normal path. |
| HIGH | Wrong behaviour on a normal path, broken error handling, API misuse. |
| MEDIUM | Wrong only on an edge case, a missing guard test for risky logic, a quality-cap breach. |
| LOW | Style, naming, comments, nits. |

- **Fix bar** (`review loop --level`, default `MEDIUM+`): fix or contest (`file:line`) CRITICAL/HIGH (never escalate/
  techdebt); fix, contest or escalate MEDIUM; LOW is optional below the bar.
- **Review loop (R28):** one round by default (owner, 2026-12-04) of 2–3 other-family reviewers (round 1 runs
  `skills/simplify/SKILL.md`), run once per lane; open findings → main fixes → one `--phase final` round, collector
  one-review, and Go round ledger rules:
  `skills/evaluate-code/SKILL.md` → Review loop. Leaves return via host transport (`internal/assets/brief/brief.tmpl`,
  `UNFIXED:`); main acts on findings immediately.
- **Broken tests (R29):** small wrong-test fixes now, else test-repair leaf (edits tests only, runs none); real
  regressions go to implementer; never delete/skip tests: `skills/subagent-workflows/references/lane-orchestrator.md` →
  Broken tests.
