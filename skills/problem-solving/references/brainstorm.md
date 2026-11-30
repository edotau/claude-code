# Brainstorm: lens review of an idea

Use it for an idea with no plan yet ("brainstorm", "half-baked idea", "stress-test this idea"). Go runs the default
concept lenses (`--lens all`) as parallel asks and files the findings in the review ledger; the model only writes
findings.

## Ask the owner first

1. What is the problem, and who feels it?
2. Who or what consumes the result (a person, a hook, an agent, another verb)?
3. What are the hard constraints?
4. What is out of scope?
5. How is it handled today, and why does that fail?
6. How will success be measured?

## The concept file

Write the answers to a file in the plan home (`rules/harness/documentation.md` → Placement) with these six headings
(any level, any case):
Problem, Consumer, Constraints, Out of scope, Today, Success. For default concept lenses, Go refuses a file missing
one before any model call (exit 2, naming them).

## Run

```bash
claude-code gemini review --concept <file> --lens all --round new --format plan
```

`claude-code review loop --concept <file>` manages the multi-round concept loop (reviewer: Pi).
`--lens` takes ids from `internal/assets/brief/lenses.json` as a comma list
or `all` (the default concept lenses). Lenses marked `any_file` run only by name, on any Markdown file, without
the heading check.
A lens that fails twice is recorded `not run`; the round is not clean. Finding ids read `gemini/contrarian-1-2`.
The read-only review tool gate refuses a lens a write.

## Triage and hand-off

Settle each finding with `claude-code review resolve` (`fix`, `contest --cite path:line` or `escalate`), then run
`--round <ledger id>` again; settled findings are not raised twice. `--format plan` prints the Context, Approaches
stubs and open Decisions of `docs/templates/plan.md`: give it to the `Plan` agent, who completes each `[STUB]`.
