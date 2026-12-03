---
description: "Run the review loop: one report round, review-and-fix rounds with --fix, or the benchmark fix loop"
argument-hint: >-
  [--mode review|bench] [--concept <file>] [--lens <ids|all>] [--rounds N] [--phase self|final]
  [--agent <a>] [--fixer <a>] [--fix] [--level CRITICAL|HIGH+|MEDIUM+|all] [--base <ref>|--commit <sha>]
  [--pkg <dir>] [--simplify=false] [--background] [--dry-run]
disable-model-invocation: true
allowed-tools: Bash(claude-code review loop *), Bash(claude-code review round *), Bash(claude-code agents result -f *)
---

# /review-loop

```text
/review-loop [--mode review|bench] [--rounds N] [scope] [flags]

  --mode review    each round: 2-3 other-family reviewers at once; with --fix also a triage and an edit of findings triaged fix (default)
  --mode bench     each round: one benchmark fix candidate, measured, kept or reverted
  --fix            review mode: fix findings and review again (default: one round, report only, nothing edited)
  --rounds N       most rounds to run (review: 1-3, default 3 with --fix; bench: candidates); a clean round ends it early
  --base <ref> | --commit <sha> | --uncommitted   review mode: what to review (default --uncommitted)
  --phase <p>       review mode: other (default), self (the fixer's family, up to 3 rounds, then main resolves) or final
                    (one other-family round, no fix pass)
  --agent <a>      review mode: the reviewers, comma list (default: 2-3 other model families than the fixer)
  --fixer <a>      review mode: the fix leaf (default claude)
  --level <bar>    review mode: least severe level reported and fixed, CRITICAL|HIGH+|MEDIUM+|all (default: report all, fix MEDIUM+)
  --concept <file> review a concept file through lenses instead of a diff (reviewer default: pi)
  --lens <ids|all> concept: which lenses run each round (default all)
  --simplify=false review mode: skip the simplify stage of round 1
  --pkg <dir>      bench mode: only candidates in this package
  --background     detach and print a job id
  --dry-run        print mode, rounds, reviewer, fixer, scope and gates; call no model
```

With `--concept`, each round is one lens review of the file and the fix leaf may edit only that file; it ends with
the `next:` command that prints the plan skeleton. The read-only review tool gate refuses a lens a write.
A diff loop runs the simplify stage first (the `review simplify` detector, one cleanup leaf, build and vet of the
touched packages), then round 1 reviews the simplified tree; there is no simplify after a clean stop. Open MEDIUM+ after
round 3 stops it as `handover`: the main session fixes what is open and runs one `--phase final` round. Rounds, stops
and bar: `rules/quality.md` → Completion.

Launcher only. Empty `$ARGUMENTS` runs the defaults; `help` prints the block above and stops. Otherwise run
`claude-code review loop` with the user's `$ARGUMENTS` as literal CLI arguments; never evaluate shell syntax or
command substitutions. The full flag list is `claude-code review loop -h`.

When the command prints a job id instead of a result, follow it with `claude-code agents result -f <id>`.

Report what the CLI printed and nothing it did not: the stop reason (`clean`, `handover`, `final`, `churn`,
`high-repeat`, `rounds`, `fixer-failed` or `simplify-failed`), rounds run, open findings by severity, tokens per
round, the simplify lines, and the test or `next:` command it names for the main session. A
nonzero exit means findings remain or the loop stopped early; say which. Do not run that test command, edit files,
resolve findings or start another loop yourself; `claude-code review round <ledger>` shows the ledger again.
