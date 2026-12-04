# Review feedback

Use it when a reviewer, a `claude-code review loop` ledger or a user comment asks for changes ("act on review
feedback").

## Receive feedback

1. **Verify before implementing.** Reproduce the issue, or read the cited `file:line`, before you change code.
2. **Ask whether it is needed.** Does the suggestion solve a real problem or a hypothetical one? Skip the
   hypothetical one and say why.
3. **Push back when justified.** If a change makes the code worse or the claim is factually wrong, say so with
   evidence (file, line, pattern) and propose an alternative.
4. **Order the work.** Findings at or above the fix bar (`rules/quality.md` → Completion) first, fixed in the same
   round without asking; then simple fixes (typos, naming); complex changes last. Only owner judgments go to the report
   as open decisions.
5. **Check the blast radius.** Before a rename or signature change, list callers with
   `claude-code graph callers <symbol>`.

## Replying

State the fix, not thanks: "Fixed. Extracted the interval constant." When a finding was wrong and you checked:
"I checked X and it does Y, so I left it; the proof is at `file:line`." Factual, no apology.

Reply where the comment was made: inside the same thread for a hosted review, in the ledger for a review loop.
End the hand-back with `UNFIXED: none` or `UNFIXED: <item>; <item>`.
