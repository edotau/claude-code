---
description: "Stress-test a concept file through the review lenses, on the pi runner in code mode by default"
argument-hint: "<concept-file> [--agent <a>] [--lens <ids|all>] [--round new|<id>] [--writes refuse|warn|allow] [--format text|json|plan]"
disable-model-invocation: true
allowed-tools: Bash(claude-code * review --concept *), Bash(claude-code review round *)
---

# /brainstorm

```text
/brainstorm <concept-file> [--agent <a>] [--lens <ids|all>] [--round new|<id>] [--format text|json|plan]

  <concept-file>   needs the headings Problem, Consumer, Constraints, Out of scope, Today, Success
  --agent <a>      who reviews: pi (default, code mode), gemini, codex, copilot, opencode or claude
  --lens <ids>     comma list of contrarian,cost,ergonomics,migration,maintenance,inventive (default all)
  --round <id>     new (default) starts a ledger; an id runs another round against it
  --writes <w>     backstop for edits git lists: refuse (default, round voided), warn or allow; the read-only tool gate prevents
  --format plan    print the plan template's Context, Approaches and Decisions skeleton
```

Launcher only. Empty `$ARGUMENTS` or `help`: print the block above and stop. Otherwise take `--agent` off
`$ARGUMENTS` (default `pi`), add `--lens all` and `--round new` when absent, and run

```bash
claude-code <agent> review --concept <concept-file> <remaining arguments>
```

with the arguments as literal CLI arguments; never evaluate shell syntax or command substitutions.
Every lens asks for code mode; an agent that cannot give it runs without and prints `codemode: off for <agent>`.

Report what the CLI printed and nothing it did not: the ledger id, each lens's status (`completed` or `not run`),
the findings, and the stop line. Exit 2 with missing headings means the concept is not ready: name the headings and
stop. Do not write or edit the concept file, resolve findings or start a plan yourself. The questions that produce
a concept file are in `skills/problem-solving/references/brainstorm.md`.
