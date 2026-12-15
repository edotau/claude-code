---
name: simplify
description: >-
  Review changed code for reuse, simplicity, and efficiency and apply safe cleanups. Use for "/simplify" or tightening
  a diff before commit; use `claude-code review run` for full review or `--doc-sweep` / `--benchmark` for sweeps.
argument-hint: "[focus on <area>] [paths...|--base <ref>]"
schema: 1
writes:
  - "**"
uses:
  - cli:graph
metadata:
  scope: global
  paths:
    - "**/*.go"
  version: "1.0.0"
---

# Simplify

Review what changed, then apply only the fixes you can show are safe. Single-pass review (`claude-code review run`,
`docs/reference/review.md`) runs static `review simplify` checks first; pass `review simplify --doc-sweep [--fix]` for
comment cleanup or `review audit --benchmark` (`docs/reference/benchmark.md`) to measure hot-path cuts. Apply rules
live in Gate below.

## Phase 1 - Scope

1. Change set: the given paths; otherwise `git diff $(git merge-base HEAD <base>)` plus untracked files
   (`git status --short` lists them). Outside a git checkout, use the most recently modified files.
2. Run the graph reports from the checkout being changed. Their output is detector input for Phase 2, not a verdict:

```sh
claude-code graph check                  # layer violations and static quality findings; report-only
claude-code graph callers <symbol>       # incoming call edges of a changed function
claude-code graph impact <path>          # affected targets; --diff <rev> scopes by revision
```

   `check` labels quality findings `func_length`, `file_length`, `import_count`, `nesting_depth` and
   `comment_length`. Read unresolved targets and notes in the output; a missing call edge does not prove code unused.
3. Count the changed lines. `focus on <area>` narrows Phase 2 to the matching angle or angles.

## Phase 2 - Review

- **Reuse:** new code duplicating an existing helper, util or standard-library call.
- **Simplification:** needless nesting, dead branches, over-abstraction and oversized functions (thresholds in Gate).
- **Efficiency:** avoidable O(n^2), repeated work, redundant allocation, process launches or I/O inside a loop.
- **Altitude:** a root-cause fix, or one more special case on top of the real problem? Locate the layer that owns the
  invariant (`internal/assets/layers.toml`) and fix it there; reuse must not add an import from a lower layer upward.

Under about 100 changed lines, make one in-context pass over all four angles. Larger diffs split by angle, each pass
reading the full diff and the graph output. Write each finding as
`file:line · angle · proposed edit · the assumption that makes it safe`.
No stated assumption means a flag, not a fix.

## Phase 3 - Apply

Merge findings that propose the same cut, then apply the safe ones under Gate. Edit in place and minimally: every
changed line traces to a finding, with no drive-by formatting or renames. After each coherent change, reread the
resulting diff for behavior changes, rerun `gofmt -l` and `go vet` on the touched packages, and exercise the changed
behavior on real input. On a regression, revert your own edit by hand and downgrade it to a flag.

## Phase 4 - Report

Per touched function: change in lines and nesting (before to after), measured where it changed. Then:

- **Applied:** `file:line`, what changed, the assumption.
- **Flagged:** not applied, and what evidence is missing or which choice is the owner's.
- **Bugs found:** `file:line`, symptom; fix it now or hand it to a fix task.
- **Skipped:** reviewed and left alone on purpose (for example a gotcha comment), with why.

State which checks ran (`graph check`, `go vet`, the live check) and which did not.

## Gate

1. **Name the assumption before each cut** ("unreachable because ___"). If you cannot finish the sentence, flag the
   finding instead of cutting.
2. **No observable check, no cut.** A cut needs a before/after run on real input, including a failing input that
   tells the intended behavior apart from the old one. Without one, flag it.
3. **Reuse first:** search the call sequence, sibling files and `git log -S <text>`. Compare a near-duplicate with its
   original for behavior the copy lost (isolation, error handling, cancellation), then consolidate at the source and
   say so.
4. **Thresholds** (`rules/quality.md`): functions <= 50 lines, files <= 1200, imports <= 25, nesting <= 4, comments
   one line <= 120 characters that explain why. Meet them by reuse and folding duplicates, never by a wrapper that
   only moves line counts. `comment_length` does not tell whether a comment explains why; read it.

## Gotchas

- Never commit; the caller decides.
- Never cut error context (`%w`), cleanup, copy boundaries or guards you cannot prove unreachable; they hold
  behavior you cannot see from the diff. A gotcha comment inside a block moves to a `memory/` note (`sym:` link)
  before it is cut (`rules/quality.md` → Comments).
- Revert a failed edit by hand; other work may share the checkout.
- The graph reports do not establish behavioral equivalence; only the assumption and the live check do.
