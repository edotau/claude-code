# Audit Modes

Read-only audits other than single-pass diff review (`../SKILL.md`). Each ends with the verdict alone on the first
line, then cited findings, then `UNFIXED: none` or `UNFIXED: <item>; <item>`.

## Plan audit

Check the plan in the plans directory (`claude-code paths plans`) against `docs/templates/plan.md`:

- Each task has disjoint `owns` paths.
- Waves match `claude-code graph split` (`intra_wave_edges: 0`).
- Each risk names the live check or `graph check` rule that catches it.
- Every acceptance criterion can be observed.

Put `READY` or `NEEDS CLARIFICATION` on the first line, then give one line per gap.

## Skill audit

Parse the skill with `internal/tools/skilldoc` (`ParseDir`, then `Validate`). It requires:

- `name` equal to the directory name, 64 chars at most.
- A `description` of 1024 chars at most that says "Use when" or "Use for".
- `schema: 1` for workflow skills (skills with typed stage blocks).
- `metadata.scope` set to `global` or `harness`.
- At most 150 lines outside the stage blocks.

Then check that every cited path, verb and ref exists in the repository.

## Claimed-done judge

Reproduce each claim on real input: run the command, read the output and compare it with a negative control. A
claim you cannot reproduce is `UNVERIFIABLE`; that is a claim status, not a verdict. Verdicts:

- `VERIFIED`: every claim was observed.
- `VERIFIED WITH CAVEATS`: the claims hold, but some verified scope is narrower than what was claimed.
- `REFUTED`: an observation contradicts a claim.

## Complexity and tech debt

Scope to a package or to the files changed in the last ten commits. Run
`git grep -n -E 'TODO|FIXME|HACK|XXX'` and `claude-code graph check`, and read the files with the most hits. Score
each item 1 to 5 on Impact, Risk and Effort, with `Priority = (Impact + Risk) × (6 − Effort)` (50 at most). Report
the top three as `| Score | File(s) | Description | Impact | Risk | Effort |`. When asked to fix, fix the top item,
rerun the scan, and stop at the first design decision.
