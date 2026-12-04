---
description: "Resolve plans and drafts directories or draft a dated implementation plan using codegraph evidence"
argument-hint: "[paths | <goal...>] [--plans-dir <dir>] [--drafts-dir <dir>] [--format text|json]"
disable-model-invocation: true
allowed-tools: Bash(claude-code paths plans *), Bash(claude-code graph *)
---

# /plan

```text
/plan [paths | <goal...>] [--plans-dir <dir>] [--drafts-dir <dir>] [--format text|json]

  paths                print resolved PLANS_DIR and PLAN_DRAFTS_DIR paths and their source
  <goal...>            gather codegraph evidence and draft a plan in docs/templates/plan.md shape
  --plans-dir <dir>    override finished plans directory for this run
  --drafts-dir <dir>   override plan drafts directory for this run
  --format text|json   output format for paths resolution (default: text)
```

Thin launcher for `claude-code paths plans` and the `Plan` subagent (`agents/Plan.md`, `docs/templates/plan.md`).

- If `$ARGUMENTS` is `help`, print the usage block above and stop.
- If `$ARGUMENTS` starts with `paths` (or is empty), run `claude-code paths plans` with any passed flags and report
  both resolved directories (`plans` and `drafts`) and their sources (`flag`, `env`, `vault`, or `default`).
- Otherwise run `claude-code paths plans`, gather blast-radius and wave-split evidence with
  `claude-code graph impact|dependents|split`, and draft the plan under the resolved drafts directory (entering
  the resolved plans directory, `plans/<repo name>/`, as `YYYY-MM-DD-<slug>.md` only after review and approval).
