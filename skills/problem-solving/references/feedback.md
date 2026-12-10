# Review feedback

Use when `claude-code review run`, a PR comment, or the owner asks for changes.

## Handling findings

1. **Verify before editing.** Read the cited `file:line` or reproduce the issue first.
2. **Filter real defects from speculation.** Fix concrete issues at or above the bar (`rules/quality.md` -> Completion)
   together in one batch without asking; skip hypothetical suggestions and state why.
3. **Contest wrong claims with proof.** If a finding is factually wrong or degrades the code, contest it with a
   repo-relative `file:line` citation and clear reasoning.
4. **Check blast radius first.** Before renaming or changing a signature, inspect `claude-code graph callers <symbol>`.
5. **Record settlements.** For review-ledger findings, record each resolution once via:
   `claude-code review settle <patch-id> <finding-id>... --resolution fix|contest|escalate|techdebt --reason "<why>"`
   (add `--cite file:line` when contesting).

## Replying

Be factual with no apology or thanks:

- Fixed: "Fixed: guarded nil receiver in `foo.go:42`."
- Contested: "Checked `foo.go:42`; `bar` is validated at `baz.go:18`, so left unchanged."

Reply in the review thread for hosted reviews or settle in the ledger for local runs. Close hand-backs with
`UNFIXED: none` or `UNFIXED: <item>; <item>`.
