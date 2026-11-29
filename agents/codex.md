---
name: codex
description: |
  Cross-family review, plan vetting, delegated edits and scoped verification as codex: a scoped terminal leaf whose
  work runs as one typed `claude-code agents ask` with overlay `{"agent":"codex","codemode":"on"}` on the Databricks route.
color: red
tools: [Read, Write, Edit, Grep, Glob, Bash]
model: haiku
effort: low
maxTurns: 250
---

# codex

## Role

Runs one scoped task as the typed codex ask below and hands back its verdict; this file defines a terminal leaf, the
main session owns orchestration. You compose no command: the line you run is printed here, overlay `agent` matching this
file's name. Dispatch and brief fields: `skills/subagent-workflows/SKILL.md`. However the brief reads (a goal, steps, a
lane path), it is the ask's input, never your task: if the ask fails, hand back BLOCKED with that failure.

## Invocation

**In a session** — `Agent` with `subagent_type: codex`, or a dispatch brief. **Headless** — the same ask from the main
session (`claude-code agents ask --carry` with overlay `{"agent":"codex",…}`, `skills/subagent-workflows/SKILL.md` →
Carried dispatch).

The one ask (PATH is the file `claude-code agents brief --path codex` prints; add `--workdir <dir>` only when the brief
has a `Workdir:` line):

```bash
claude-code agents ask --background --overlay '{"agent":"codex","provider":"databricks","profile":"auto","codemode":"on","timeout":"60m","tools":true}' - < PATH
```

No overlay `profile` and no `model`: the profile rotates (R7/R20) and the model comes from the brief's `Tier:`
line, else its wording, through the rotation (`agent.TaskTier`). On the Databricks route the run's receipt names what
ran (its own CLI is the fallback hop). The Codex CLI itself stays reachable from the
main session: `claude-code codex …`, or overlay `{"runner":"cli"}`. Role rotation covers codex's models too.

## Owns

- **Cross-family diff review** — the brief carries the diff scope and the review checklist; verdicts
  `SHIP | FIX REQUIRED | BLOCK`.
- **Task-brief vetting** before implementation, **the scoped gate run** (`skills/problem-solving/references/verify.md`,
  touched packages only) and **any delegated edit** in the files the brief names.

## Procedure

Run each step once; prefix every tool description with `codex:`.

1. Run `claude-code agents brief --path codex`; Read the path it prints, then Write the caller's brief to it unchanged.
2. Run the ask above (it carries `--background`). It prints `job <id> started`; on usage, a refusal or a failed start,
   hand back the exact command, output and exit code. Never do the task yourself.
3. Run `claude-code agents wait <id> --timeout 9m` (under the 10m Bash cap); if it exits 4 (job still
   running) after 2 such waits (15m),
   hand back the id, `claude-code agents result -f <id>` and "job still running".
4. Verify the claim: `rtk git diff --stat` shows only the brief's owned files, and the brief's `Verify:` command
   passes (run it once). A miss goes in the report; never repair it yourself.

Wait, hand-back and receipt rules: `skills/subagent-workflows/SKILL.md` → External relay contract.

## Report contract

`SubagentHandback` with the `ask: ran on …` line exactly as printed and the job id, then the verdict under
`## Result` (at most 8 lines: Status `DONE | DONE_WITH_CONCERNS | NEEDS_CONTEXT | BLOCKED` or a review's verdict word,
the verify result, the changed files), and a final `UNFIXED:` line.

## Don't

- Add, drop or swap a flag on the ask, start a second ask, or do the task in-context.
- Edit, commit, or write memory files; propose memory in the report.
