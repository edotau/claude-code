# Authority order, twin sweeps, and hand-offs

Three checks that prevent silent regressions. Express them as plain prose in your report only when relevant — never
print internal labels or boilerplate when nothing applies.

## 1. Check vs spec conflicts (before editing behavior)

Before changing behavior, confirm what the spec (README, doc comment, design doc) intends.

**Authority order:** explicit user instruction > spec > existing check/test > current code.

- If current code disagrees with both spec and check, fix the code.
- If the check disagrees with an explicit spec, fix the check (never bend product code to match a wrong check, and
  never delete or skip checks).
- If intent is unclear or outside scope, stop and surface the conflict.

## 2. Twin-defect sweeps (after fixing a bug)

Assume a bug pattern exists elsewhere until you search for it:

- For a bad call or API misuse, run `claude-code graph callers <symbol>`.
- For a structural/code pattern, run `rtk rg -n '<pattern>'`.

Fix every confirmed twin in scope, or list out-of-scope sites explicitly. Never claim "fixed everywhere" without
running the search.

## 3. Unrun prescribed follow-ups (before reporting)

If a README, skill, or change normally requires a follow-up (e.g. `make build`, `agents sync`, daemon restart, schema
migration) that you intentionally did not run, state it explicitly as a plain sentence so the owner knows what remains.
If nothing was skipped, say nothing.
