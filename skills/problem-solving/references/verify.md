# Verify before claiming done

Run the check in the current turn, read its output, then claim. Earlier results in the session do not count.

```text
IDENTIFY -> RUN -> READ output -> VERIFY exit code -> CLAIM
```

## Gate sequence

Order follows `rules/quality.md` -> Verification Order:

1. **BUILD & VET:** `rtk go build ./...` and `rtk go vet ./...` (or `rtk make compile`).
2. **GRAPH & QUALITY CHECK:** `claude-code graph check` and `claude-code review simplify` (or `rtk make lint`) report
   zero unwaived layer or quality-cap violations on touched files.
3. **LIVE CHECK:** run each changed CLI verb, endpoint, or flow on real input. Include a negative control (an input
   that must fail) when guarding an invariant. State "not applicable" for docs-only changes.
4. **TESTS (main / land only):** follow R15/R16/R41 — leaves run no tests and add none; main runs scoped or head
   tests (`rtk go test -count=1 <pkgs>`) and repairs existing tests broken by the change.
5. **SINGLE-PASS REVIEW & BENCHMARK:** `claude-code review run --format stream` (`docs/reference/review.md`), settling
   open findings via `claude-code review settle`; pass `review audit --benchmark` / `review run --benchmark`
   (`docs/reference/benchmark.md`) on hot-path changes and `clean --doc-sweep` for comment cleanup.

## Static checks and guard rules

- `claude-code graph check --format json` outputs structured violations; `--waived` lists active waivers.
- Never silence a checker with a waiver, suppression comment, or thin wrapper; refactor to pass.
- Check the command's own exit code. Piping into `head` or `tail` masks failures unless `set -o pipefail` is active.
- When IDE diagnostics are exposed, treat them as an independent signal and separate pre-existing issues from new ones.
- Never skip a failing gate silently; if a step requires credentials, external state, or owner action, stop and state
  exactly what could not be verified.

## Claim discipline

"Should work", "confident", "passed earlier", and an unverified subagent reply are not evidence.

| Claim | Required proof |
| --- | --- |
| Bug fixed | Original failure re-run and observed gone, plus twin-site search result |
| Subagent done | Diff inspected (`rtk git diff <base>..<head>`) and at least one claim re-run |
| Requirements met | Each requested item checked against observed output, not just a green build |

Keep gate numbers and retry counts out of user-facing prose; report the outcome, commands run, and any limits plainly.
