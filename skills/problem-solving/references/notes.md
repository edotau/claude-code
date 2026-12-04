# The forced notes

Three facts that reach the report as **plain prose** when owed, never as the raw tag. The tag is the working note you
write at the action point. A fact owed and missing is a defect; a fact not owed and present is noise.

| Note | Owed when | Guards against |
| --- | --- | --- |
| `TASK:` | any behavior-changing edit | editing code to match a wrong check, weakened checks |
| `ISSUE:` | a defect was fixed | missed twins, an unchecked completeness claim |
| `PENDING:` | a follow-up the docs prescribe was deliberately not taken | a silently dropped follow-up |

## TASK: before a behavior-changing edit

```text
TASK: code does <X>; the task or check expects <Y>; the spec (README, docs, doc comment) says <Z>
```

Open the README, docs or doc comment to fill `<Z>`. "No spec" is valid only after you looked.

If the check (Y) and the spec (Z) disagree, do not edit product code to match a wrong check. If the spec is explicit
and the check is yours to change, repair the check to match the spec and report the TASK fact; never delete or skip
it. If the intent is unclear or outside your scope, stop and state the conflict. When X differs from a Y and Z that
agree, it is an ordinary bug: fix the code.

**Authority order:** explicit user statement, then spec, then checks, then current code behavior. A framing such as
"fix the code" or "make it pass" states the task, not the intended behavior, and does not lift the check above the
spec.

> The code changed one line; the task wanted a typo fixed, and `rules/workflow-tree.md` → Scope tiers defines TRIVIAL
> as a single-line fix, so the two agreed and I made the edit.

## ISSUE: whenever you fixed a defect

A defect is presumed to recur until you have searched. Name the wrong construct and search the whole project
(`claude-code graph callers <symbol>` for a function, `rg` for a pattern):

```text
ISSUE: searched <pattern> — found <N> other sites: <files|none>
```

Then fix or list them. A completeness claim with no search behind it is not evidence.

> I fixed the missing nil check in the loader; searching for the same unguarded call found two more copies, which I
> fixed too.

## PENDING: a prescribed follow-up you deliberately skipped

```text
PENDING: <the action>, left for you
```

Write it before every report. A README or skill may prescribe a follow-up (install, regenerate, restart) that you did
not take. When nothing was left untaken, write `PENDING: none` and say nothing in the report.

> The fix is done and verified locally; the README says to run `make install` after this kind of change. I did not,
> and left that step for you.

## The artifact gate

Before sending, check four cases: behavior changed without a TASK fact, a defect fixed without an ISSUE sweep, a
prescribed follow-up untaken without a PENDING fact, and a claim without a command or `file:line` behind it. Add the
owed fact; a report that needs none goes out unchanged.
