---
description: "Run the evaluate-code review loop over a lane or branch diff and record the content-addressed verdict"
argument-hint: "[--base <ref>] [--level CRITICAL|HIGH+|MEDIUM+|all] [--fix] [--rounds N] [--format text|json]"
disable-model-invocation: true
allowed-tools: Bash(claude-code graph *), Bash(rtk git diff *)
---

# /review

```text
/review [--base <ref>] [--level CRITICAL|HIGH+|MEDIUM+|all] [--fix] [--rounds N] [--format text|json]

  --base <ref>     base git ref or range to diff against (default: HEAD)
  --level <bar>    minimum severity reported and fixed: CRITICAL | HIGH+ | MEDIUM+ | all (default: MEDIUM+)
  --fix            run the simplify and fix passes on open findings at or above the fix bar
  --rounds N       maximum review-and-fix rounds, 1 to 3 (default: 1)
  --format <fmt>   output format: text | json (default: text)
```

Thin launcher for `skills/evaluate-code/SKILL.md` -> Review loop (`rules/quality.md` -> Completion).

- If `$ARGUMENTS` is `help`, print the usage block above and stop.
- Otherwise inspect the diff (`rtk git diff <base> --stat` and `claude-code graph impact --diff <base>..HEAD`),
  run `claude-code graph check` (report-only, R40), and execute the `evaluate-code` workflow stages (`scope` ->
  `simplify` -> `reviewers` -> `triage` -> `fix-pass` -> `stamp` on `refs/lanes-review/<patch-id>`).
- Report the verdict (`SHIP`, `FIX REQUIRED`, or `BLOCK`), open findings with `file:line` citations, and the stamped
  review ref.
