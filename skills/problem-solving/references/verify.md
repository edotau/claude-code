# Verify before claiming done

The gate chain behind Step 5: the observation rule, the ordered gates, the bounded loop.

## The rule

Run the verification command in this message, read its output, then claim. A result from earlier in the session does
not count.

```text
IDENTIFY -> RUN -> READ output -> VERIFY success -> CLAIM
```

## Gate sequence

Order follows `rules/quality.md` → Verification Order. The rebuild has no tests yet, so the live check carries the
behavior proof.

1. **BUILD:** `go build ./...` compiles every package.
2. **VET:** `go vet ./...` passes; name the package you touched when you scope it.
3. **GRAPH CHECK:** `claude-code graph check` reports no unwaived layer or quality-cap violation on the touched
   packages. It reports and exits 0 unless you add `--exit-code`.
4. **LIVE CHECK:** run each changed CLI verb, flow or route on real input. Add a negative control, an input that must
   fail, when the change guards something. Say "not applicable" for a docs-only change.
5. **REVIEW LOOP:** `skills/evaluate-code/SKILL.md` over the lane diff (`claude-code review diff <base>..<head>`
   assembles it); resolve findings at or above the fix bar in `rules/quality.md` → Completion.

## Gate loop

Repeat gates 1 to 4 while you fix failures with the smallest change. Per gate:

- **Build or vet:** fix the reported line and re-run the same command.
- **Graph check:** read the rule name in the finding (`upward`, `func_lines`, ...); fix the import or extract a
  helper. Do not add a waiver to pass.
- **Live check:** trace the observed failure to its first wrong value before you edit.
- **Review:** resolve each finding once, or contest it with `file:line`.

A leaf reports the gates it ran and hands the rest to the caller; it never claims a gate it did not run.

## Static checks

- `claude-code graph check --format json` gives rows for scripts; `--waived` lists the waivers in force.
- Never silence a checker with a waiver, a suppression comment or a wrapper; refactor to pass.
- Judge a command by its own exit code. A pipe into `tail` or `head` hides it; keep the status or use
  `set -o pipefail`.
- When your editor exposes diagnostics, they are an independent check; do not claim one from a CLI run alone, and
  identify findings that existed before your change.

## Report format

State the outcome, the commands actually run with their exit status, and concrete limits, in plain prose or a short
check and result table. Leave gate numbers and iteration counts out of the user-facing text.

## Escalation

Never skip a failing gate without saying why. A change that needs a data migration or an action outside the repo
stops there: describe it and ask the user to run it.

## Claim discipline

You cannot claim a pass you did not run in *this* message. "Should work now", "I am confident", "the build passed
earlier" and an agent's own success report are not evidence; check a subagent's work from the diff
(`git diff <base>..<head>`) and re-run one of its claims.

| Claim | Requires |
| --- | --- |
| Bug fixed | The original symptom re-run and gone, not "code changed, assumed fixed" |
| Agent completed | The diff showing the changes |
| Requirements met | A line-by-line checklist against the request, not a green build |

Stop on "should", "probably" or "seems to", and on satisfaction voiced before the check ("Done!"): run the check
first.
