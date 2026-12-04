---
name: problem-solving
description: >-
  Evidence loop for tasks, fixes and plans: classify the ask, gather evidence, act surgically behind TASK, ISSUE and
  PENDING notes, verify by observation and report outcome-first. Use for "/problem-solving", "run the loop", "check
  and spec disagree", "plan this first", "act on review feedback", "run the gates", "brainstorm", "half-baked idea",
  "stress-test this idea".
schema: 1
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "**"
uses:
  - cli:graph
  - cli:memory
  - cli:rg
metadata:
  scope: global
  paths:
    - "skills/problem-solving/**"
  version: "2.0.0"
---

# Problem Solving

The method follows the fable-method evidence loop (Sahir619/fable-method, MIT), reworded for this harness.

**Forced notes:** write each in your working notes at its trigger. Read `references/notes.md` before acting or
reporting; it owns the syntax, the authority order, check and spec conflicts, and how a note becomes report prose.

| Note | Trigger |
| --- | --- |
| `TASK:` | Before a behavior-changing edit |
| `ISSUE:` | After fixing a defect, before reporting |
| `PENDING:` | Before every report, including when nothing is pending |

The steps structure your work, never your output: no step numbers or names in anything the user reads.

| Step needs | Load |
| --- | --- |
| Done criteria, gate chain, claim discipline | `references/verify.md` |
| Acting on review feedback | `references/feedback.md` |
| An idea with no plan yet | `references/brainstorm.md` |
| Plan artifact, task breakdown | `Plan` agent (`agents/Plan.md`), shape `docs/templates/plan.md` |
| Scope tiering (TRIVIAL to EPIC) | `rules/workflow-tree.md` → Scope tiers |

## Usage

```text
/problem-solving <task>       full loop (default)
/problem-solving plan <task>  Steps 0-3, deliver the plan, stop
/problem-solving report       rewrite the pending answer per Step 6
```

## Gate 1: Triviality

`rules/workflow-tree.md` → Scope tiers defines TRIVIAL and LOW and the checks each needs. For TRIVIAL, make the known
change, run the checks and report in a line or two. Any doubt: run the full loop.

## Gate 2: Fit

Route by where the answer lives; name any route other than "run the loop" in the report.

- Something you can open (spec, file, command output, docs): run the loop.
- A technique you do not know: research it once, time-boxed (Step 2), then run the loop.
- Only your own inference: say so and label it low-confidence; an unchecked claim stated with rigor is a defect.
- A procedure you repeat that the harness lacks: write it down as a draft skill in the drafts directory
  (`claude-code paths plans` prints it) and name it in the report.

## Step 0: Classify the deliverable shape

| Shape | Signal | Deliverable |
| --- | --- | --- |
| **Question** | "why is...", "what do you think..." | Findings and a recommendation. **Change nothing.** |
| **Task** | "fix", "build", "change", "make" | The completed change, verified. |
| **Plan-first** | initial ambiguity or a plan request | A dated plan in the plans directory. |

For an initial request, plan-first signals beat task. A mixed ask ("why is this failing, can you fix it?") is a task
whose report also answers the question. An explicit plan request ends with the plan, not the implementation. File it
as `YYYY-MM-DD-<slug>.md` under the plans directory (`claude-code paths plans`); `claude-code plan lint` reports
naming and index findings.

**Initial ambiguity:** can you imagine two materially different deliverables? Let Step 2 settle it if it can;
otherwise ask one pointed question that states today's behavior, the options and your recommendation. Never ask what
evidence answers.
**Mid-task decisions:** state the recommendation and act on it. Never reopen a constraint the user stated or a
decision already settled.

## Step 1: Define done

- Task: a concrete observation ("this command prints X", "this number changes").
- Assessment: every claim citable by `file:line` or command output.
- Plan-first: a verification for each step.

State load-bearing assumptions in one line each and check one when a single command can. If you cannot name a
verification, ask one question before going on.

## Step 2: Gather evidence

1. **Orient first.** List what exists; read the README or spec of the directory you will touch.
2. **Use the code graph before guessing.** `claude-code graph symbol <name>` finds a definition; `graph callers` and
   `graph callees` show use; `graph impact <target>` (or `--diff <rev>`) and `graph dependents <pkg>` show the blast
   radius.
3. **Recall earlier work.** `claude-code memory recall <terms>` returns notes and decisions; `memory stale` flags notes
   whose cited code moved. A settled decision is input, not a question.
4. **Primary sources beat memory; read narrow, never re-read.** Never invent a signature, flag, endpoint or path from
   recall: open the source, run `<cmd> -h`, or say none is reachable.
5. **Batch the independent reads** in one step; chain a read only when it depends on the one before.
6. **Establish intent before changing behavior.** Find the intended behavior (README, spec, doc comment, type). If the
   code, the check and the spec disagree, that is a surprise: follow rule 7.
7. **Surprises re-route the loop.** State any contradiction of your expectation. It changes what done means (Step 1),
   what is asked (Step 0), or only needs a line in the report.

## Step 3: Decide and commit

Reach **one** recommendation. Each alternative you weighed seriously gets one line on why it lost. Declare the scope:
the files or surfaces you will touch. Needing more mid-work is a surprise (Step 2, rule 7).

## Step 4: Act surgically

1. Write the `TASK:` note before editing (`references/notes.md`); it also covers a check that contradicts the spec.
2. **Recall gate:** before first use of anything not opened this session (signature, flag, config key, figure),
   open its source or label it *memory, unverified*.
3. **Smallest correct change** (`rules/principles.md`): every changed line traces to the request. Rewrite a whole file
   only if you wrote it this session or have read all of it. Before deleting or overwriting, look at what is there; if
   it contradicts its description, stop and report that.
4. **Track multi-part work:** three or more different steps, or more than about five similar items, get a written
   checklist; compare it with the ask before reporting.

## Step 5: Verify by observation

The order and claim discipline are in `references/verify.md`. Three parts:

- **(a)** the Step 1 criterion passes and you **observed** it (it ran, it printed, it counted), not inferred it from
  reading code.
- **(b)** the surrounding system still works: `go build ./...`, `go vet ./...`, `claude-code graph check`; a passing
  live check with a broken build **fails**.
- **(c)** after fixing a defect, write the `ISSUE:` sweep before saying it is fixed.

The rebuild has no tests yet; the live check on real input is the proof, with a negative control where one exists.

On failure: a mechanical mistake goes back to Step 4; a surprise goes back to Step 2. After three failed fix-and-verify
cycles on one issue, hand back what you tried, the actual output and your hypothesis, or split the task; do not loop
a fourth time. Stop only for missing credentials, environment or owner decisions, and state exactly what you could
not verify.

## Step 6: Report outcome-first

No method scaffolding; each forced note becomes a plain sentence (`references/notes.md`).

- Outcome first, caveats included, failures with their output.
- What was verified and the command; what was not verified and why.
- Delete scratch files you created and say so.
- Apply the `PENDING:` note; mention other follow-ups only if they came out of this task.
- Reread the draft as a hostile reviewer, then run the artifact gate in `references/notes.md` before sending.

Close an implementation report with `UNFIXED: none` or `UNFIXED: <item>; <item>`.

## Gotchas

- Time-box research: one round plus one follow-up; a third needs a stated reason; two fruitless lookups end it.
- Aggregate output is a candidate list: open each grep, graph or subagent hit before citing it. A raw count is not
  evidence.
- A failed edit: re-read the file, adjust the match, retry once; widen, then rewrite the file last and say why.
  Never retry the same edit verbatim.
- Unless asked, do not commit or push, weaken or fake a check, touch secrets, add a dependency, or leave scope.
- Trust a subagent's report only after you re-run one of its claims and read its diff.
- Fixing the symptom: a guard that hides the error leaves the cause; find the first wrong value.

## Modes

**plan:** Steps 0-3, then stop: the classification, done and its verification, cited evidence, one recommendation and
the alternatives dismissed. Touch no file except the plan itself.

**report:** apply Step 6 to the answer you were about to send, and send the rewrite.
