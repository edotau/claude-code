# Verify before claiming done

problem-solving Step 5's gate chain: the iron law, the ordered gates, the bounded loop.

## Iron Law

Before claiming completion, run the verification command, read the output, then claim. Stale results from earlier in
the session don't count.

```text
IDENTIFY → RUN → READ output → VERIFY success → CLAIM
```

## Gate Sequence

Order and owner: `rules/standards/quality.md` → Verification Order: lint every iteration, live check, the review loop
(simplify is its round 1), then the head test once after landing; the full build + suite + security scan
only before a push (main session only). Leaf check: `claude-code agents lint <files>`; fix yours with `claude-code
agents format --path <files>`. Gate names for the report:

```text
Gate 1: FORMAT/LINT   — formatters + linters clean                         — every iteration
Gate 2: SCOPED TESTS  — the tests for the packages/modules touched, named  — main session, once at the head after landing
Gate 3: FINAL PASS    — full build + full test suite + security scan      — before a push, main session
Gate 4: AUTH/SEC      — auth verification (auth changes only); no hardcoded secrets — part of the final pass
Gate 5: REVIEW LOOP   — `review loop` on the diff, simplify in its round 1 — every lane, before Gate 2
Gate 6: DIFF REVIEW   — diff matches intent, no unrelated changes?        — part of the final pass
```

## Gate Loop (max 5 iterations per change set)

Each iteration runs Gate 1 only, fixing failures minimally. Once clean, run Gate 5, then Gate 2 once at the head; Gates
3, 4 and 6 run once before a push. Only a failing final pass returns to Gate 1; after 5 iterations, escalate with the
remaining failures. Gates 2, 3, 4 and 6 belong to the main session at the branch head after landing; a subagent stops
after Gate 1 (`claude-code agents lint <files>`); its test rule is `quality.md` → Verification Order step 3.

Per-gate fixes:

- **Format** — auto-fix and re-run.
- **Lint** — fix only the flagged lines.
- **Scoped tests** — a failing test is guilty until traced: `rules/standards/testing-guidelines.md` → TEST.
- **Final pass** — trace the failure to its package, fix minimally, re-run from Gate 1; no second full run until the
  next iteration is clean.

## Report Format

```text
VERIFICATION REPORT (iteration N/5)

| Gate         | Status             | Details                                   |
|--------------|--------------------|--------------------------------------------|
| Format/Lint  | PASS/FAIL          | <output summary>                          |
| Scoped Tests | PASS/FAIL          | <packages>: N passed, N failed            |
| Final Pass   | PASS/FAIL/PENDING  | full build + full test suite + security scan |
| Auth/Sec     | PASS/SKIP          | <findings>                                |
| Diff         | PASS/FAIL          | <scope check>                             |

Verdict: PASS / FAIL (Gate N)
```

## Escalation

Never skip a failing gate without documenting why. Migration needed → stop and ask the user to run it manually.

## Claim Discipline

**If you haven't run the verification command in *this* message, you cannot claim it passes.** Stale output, "should
work now", "I'm confident", "the linter passed" and an agent's own success report are non-evidence; verify a
subagent's work from the VCS diff.

| Claim | Requires |
| --- | --- |
| Bug fixed | The original symptom re-tested — not "code changed, assumed fixed" |
| Agent completed | VCS diff showing the changes |
| Requirements met | Line-by-line checklist — tests passing is not it |

**STOP** on "should"/"probably"/"seems to", or satisfaction voiced before verification ("Done!", "Perfect!"),
including paraphrases.
