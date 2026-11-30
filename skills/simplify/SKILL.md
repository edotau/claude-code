---
name: simplify
description: >-
  Review changed code for reuse, simplification, efficiency and altitude, then apply safe fixes (quality.md
  Completion, review loop round 1; overrides /simplify). Use for "/simplify", "simplify this", "clean up the diff",
  "tighten before commit". Not for /code-review.
argument-hint: "[focus on <area>] [paths…|--base <ref>]"
---

# Simplify

Review what changed, then apply only the fixes you can prove safe. Replaces the built-in `/simplify` (stock
behavior: [builtin-behavior.md](references/builtin-behavior.md)); its apply-gate is the Gate section below
(`rules/standards/quality.md` → Completion points here).

## Phase 1 - Scope

1. Change set: given paths; else `git diff $(git merge-base HEAD <base>)` plus untracked files; in a non-git
   directory, the most recently modified files.
2. Run `claude-code review simplify [paths…] [--base <ref>]` (`-h` lists `--json`, `--threshold`); its complexity
   and size findings are detector input for Phase 2, not a verdict.
3. Count changed lines; `focus on <area>` narrows Phase 2 to matching angle(s).

## Phase 2 - Review

- **Reuse**: new code duplicating an existing helper, util or stdlib call.
- **Simplification**: needless nesting, dead branches, over-abstraction and oversized functions (see thresholds below).
- **Efficiency**: avoidable O(n²), repeated work, redundant allocation or I/O.
- **Altitude**: root-cause fix, or one more special case on top of the real problem?

Under ~100 changed lines, one in-context pass over all four; otherwise four parallel read-only reviewers (one per
angle), each given the full diff and detector output. Findings: `file:line · angle · proposed edit · the assumption
that makes it safe`. No stated assumption = a flag, not a fix.

## Phase 3 - Apply

Merge duplicate findings, then apply the safe ones, gated by the Gate section below.
Edit in place and minimally: every changed line traces to a finding; no drive-by formatting or renames.
Re-run lint and the live check; on a regression revert your edit by hand and downgrade it to a flag.

## Phase 4 - Report

Per touched function: Δ lines and Δ complexity (before → after). Then:

- **Applied**: `file:line`, what changed, the assumption.
- **Flagged**: not applied, and why (no covering test, unprovable assumption, owner decision).
- **Bugs found**: `file:line`, symptom; fixed right away (CLAUDE.md guideline 3), or a fix leaf dispatched.
- **Skipped**: reviewed and left alone on purpose (e.g. gotcha comment kept), with why.

State which gate steps ran (lint, scoped tests, live check) and which did not.

## Gate

1. **Name the assumption before each cut** ("unreachable because ___"); can't finish the sentence → flag, don't cut.
2. **No covering test → flag, don't cut.** In a leaf, run the permitted static check before and after and record the
   assumption; do not claim scoped tests passed. Main/collector owns test execution (`rules/standards/quality.md` →
   Verification Order); if a cut requires fresh runtime proof before applying, flag it for main.
3. **Reuse first**: grep the call sequence, sibling files and `git log -S`; compare a near-duplicate with its original
   for behavior the copy lost (isolation, error handling), then consolidate at the source (say so).
4. **Thresholds**: `rules/standards/quality.md` → Code Quality Checklist and `claude-code review simplify` findings.

## Gotchas

- Never commit; the caller decides.
- Never cut gotcha comments, distinct test scenarios, error context (`%w`) or unprovable guards;
  they hold unseen behavior.
- A leaf never runs tests; the main session runs the scoped tests, so a leaf reports which gate steps ran.
- Revert a failed edit by hand; the checkout is shared (`CLAUDE.md` → Hard rules (always on)).
