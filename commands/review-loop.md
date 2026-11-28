---
description: "Run the review loop for N rounds: classic review-and-fix, or the benchmark fix loop"
argument-hint: "[--mode review|bench] [--concept <file>] [--lens <ids|all>] [--rounds N] [--agent <a>] [--fixer <a>] [--base <ref>|--commit <sha>] [--pkg <dir>] [--simplify=false] [--background] [--dry-run]"
disable-model-invocation: true
allowed-tools: Bash(claude-code review loop *), Bash(claude-code review round *), Bash(claude-code agents result -f *)
---

# /review-loop

```text
/review-loop [--mode review|bench] [--rounds N] [scope] [flags]

  --mode review    each round: a fresh other-family review, a read-only triage, then an edit for findings triaged fix (default)
  --mode bench     each round: one benchmark fix candidate, measured, kept or reverted
  --rounds N       most rounds to run (default 1); a clean round ends it early
  --base <ref> | --commit <sha> | --uncommitted   review mode: what to review (default --uncommitted)
  --agent <a>      review mode: the reviewer (default: another model family than the fixer)
  --fixer <a>      review mode: the fix leaf (default claude)
  --concept <file> review a concept file through lenses instead of a diff (reviewer default: pi)
  --lens <ids|all> concept: which lenses run each round (default all)
  --simplify=false review mode: skip the final simplify stage
  --pkg <dir>      bench mode: only candidates in this package
  --background     detach and print a job id
  --dry-run        print mode, rounds, reviewer, fixer, scope and gates; call no model
```

With `--concept`, each round is one lens review of the file and the fix leaf may edit only that file; it ends with
the `next:` command that prints the plan skeleton. The read-only review tool gate refuses a lens a write.
A diff loop runs its rounds, then, on a clean stop, one simplify stage (the `review simplify` detector, one cleanup
leaf, build and vet of the touched packages), then one confirming review if simplify changed files; that review never
starts another fix or simplify.

Launcher only. Empty `$ARGUMENTS` runs the defaults; `help` prints the block above and stops. Otherwise run
`claude-code review loop` with the user's `$ARGUMENTS` as literal CLI arguments; never evaluate shell syntax or
command substitutions. The full flag list is `claude-code review loop -h`.

When the command prints a job id instead of a result, follow it with `claude-code agents result -f <id>`.

Report what the CLI printed and nothing it did not: the stop reason (`clean`, `churn`, `high-repeat`, `rounds`,
`fixer-failed` or `simplify-failed`), rounds run, open findings by severity, tokens per round, the
simplify lines, and the test or `next:` command it names for the main session. A
nonzero exit means findings remain or the loop stopped early; say which. Do not run that test command, edit files,
resolve findings or start another loop yourself; `claude-code review round <ledger>` shows the ledger again.
