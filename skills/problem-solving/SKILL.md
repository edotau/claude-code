---
name: problem-solving
description: 'Evidence loop for tasks, fixes and plans: act surgically behind TASK/AUTH/ISSUE/PENDING notes, verify by observation and report outcome-first. Use for "/problem-solving", "run the loop", "tests disagree with spec", "plan this first", "act on review feedback", "run the gates", "brainstorm", "half-baked idea", "stress-test this idea".'
when: Task, fix or plan work needing the evidence loop, gates or brainstorm
metadata:
  version: 2.0.0
---

# Problem Solving

Derived from [Sahir619/fable-method](https://github.com/Sahir619/fable-method) (MIT).

**Forced notes:** write each at its trigger in working notes. Read `references/notes.md` before acting or reporting;
it owns syntax, authority order, check/spec conflicts and conversion to user-facing prose.

| Note | Trigger |
| --- | --- |
| `TASK:` | Before a behavior-changing edit |
| `AUTH:` | Before an irreversible or outward-facing action |
| `ISSUE:` | After fixing a defect, before reporting |
| `PENDING:` | Before every report, including when nothing is pending |

The steps structure your work, never your output: **no step numbers or names in anything the user reads.**

| Step needs | Load |
| --- | --- |
| Done criteria, gate chain, claim discipline | `references/verify.md` |
| Acting on review feedback | `references/feedback.md` |
| An idea with no plan yet (lens review) | `references/brainstorm.md` |
| Plan artifact, task breakdown | `Plan` agent (`agents/Plan.md`) |
| Scope tiering (TRIVIAL→EPIC) | `rules/harness/workflow-tree.md` → Scope tiers |
| Detectors over a plan | `claude-code plan goals\|assumptions` |

## Usage

```text
/problem-solving <task>       full loop (default)
/problem-solving plan <task>  Steps 0-3, deliver the plan, stop
/problem-solving report       rewrite the pending answer per Step 6
```

## Gate 1 — Triviality

Use `rules/harness/workflow-tree.md` → Scope tiers for TRIVIAL and LOW, including their required checks.
For TRIVIAL, make the known change and report concisely. Any doubt: full loop.

## Gate 2 — Fit

Route by where the answer lives; name any route other than "run the loop" in the report.

- Something you can open (spec, file, output, docs) → run the loop.
- A technique you don't know → research it (Step 2, time-boxed), then loop.
- Only your own inference → say so, label it low-confidence (failure mode 18, costume rigor).
- A recurring procedure the harness lacks → `claude-code memory feedback promote <id> --to skill`.

## Step 0 — Classify the deliverable shape

| Shape | Signal | Deliverable |
| --- | --- | --- |
| **Question / assessment** | "why is…", "what do you think…", user thinks aloud | Findings + a recommendation. **Change nothing.** |
| **Task** | "fix", "build", "change", "make" | The completed change, verified. |
| **Plan-first** | initial ambiguity, unapproved outward action, or plan request | Dated plan (R18); see below. |

For an initial request, plan-first signals beat task; a mixed ask ("why is this failing, can you fix it?") is a task
whose report also answers the question. An explicit plan request ends with the plan, not implementation.

**Initial ambiguity:** two materially different deliverables imaginable? Let Step 2 settle it if it can; else ask
one pointed question with your recommendation and wait. Never ask what evidence answers.
**Mid-task decisions:** state the recommendation and act under `rules/standards/principles.md` → Approval and stops;
its permission, restriction (denied, R40), component-change and data-deletion exceptions still apply.
Outward actions need Step 3's authorization. Never re-litigate stated constraints or settled decisions.

## Step 1 — Define done

Task: a concrete observation (this test passes, this number changes). Assessment: every claim citable by file:line
or command output. Plan-first: a per-step verification. State load-bearing assumptions; check one if a single tool
call can. No nameable verification → ask one question first.

## Step 2 — Gather evidence

1. **Orient first.** Enumerate what exists; the README or spec of the directory you will touch is always read.
2. **Primary sources beat memory; read narrow, never re-read.** Never invent a signature, endpoint, payload shape or
   path from recall: fetch current docs (`opencode` agent in DOC-LOOKUP mode, Context7 MCP, `web-explorer`, installed
   source) or say none is reachable.
3. **Parallelize the independent and expensive** (fetches, lookups, explorations) in **one** batch; chain local reads
   only when each shapes the next (`skills/subagent-workflows/SKILL.md` → Phase 2: dispatch).
4. **Establish intent before changing behavior.** The culprit is the code or the check: find the intended behavior
   (README, spec, docstring, type); any two of code, check, spec disagreeing is a surprise → rule 5.
5. **Surprises re-route the loop.** State any contradiction of your expectation: it changes what done means → Step 1;
   what's asked → Step 0; otherwise report and continue.

## Step 3 — Decide and commit

Synthesize **one** recommendation; alternatives you seriously weighed get one line each on why they lost.

Before any irreversible or outward-facing action, apply `references/notes.md` → AUTH; local edits need no quote.

Declare the scope (files or surfaces touched); needing more mid-work is a surprise (Step 2 rule 5).

## Step 4 — Act surgically

1. Apply `references/notes.md` → TASK before editing; it owns spec/check conflict handling and test-repair scope.
2. **Recall gate**, before first use of anything not opened this session (signature, endpoint, config key, price,
   figure, regulation): open its source, or label it *memory, unverified*.
3. **Smallest correct change** (`rules/standards/principles.md`). Rewrite a whole file only if you authored it this
   session or have fully read it. Before deleting or overwriting, look at what's there; if it contradicts its
   description, stop and surface that.
4. **Track multi-part work**: ≥3 heterogeneous steps or >~5 similar items get a written checklist; audit it against
   the ask before reporting.

## Step 5 — Verify by observation

Iron law and gate chain: `references/verify.md`. Three parts:

- **(a)** the Step 1 criterion passes, **observed** (it ran, it rendered, it counted), not inferred from reading code.
- **(b)** the surrounding system still works (build, lint, and for the main session the scoped tests, of the touched
  area); a green targeted check with a broken build **fails**.
- **(c)** after fixing a defect, write the forced `ISSUE:` sweep before reporting it fixed (`references/notes.md`).

Code: live first (on the Mac, R19), then tests with teeth (`rules/standards/testing-guidelines.md`).

On failure: a mechanical mistake → Step 4; a surprise → Step 2. After 3 failed fix-verify cycles on one issue,
a leaf hands back attempts, actual output and hypothesis. Main triggers a redesign (`Plan` leaf per
`rules/standards/quality.md` → Completion) or splits the task (R34), rather than stopping at the retry limit.
Stop only for external credentials, environment or owner permissions; state exactly what cannot be verified.

## Step 6 — Report outcome-first

No method scaffolding; each forced note becomes its plain sentence (`references/notes.md`).

- Outcome-first, caveats mandatory, failures with their output: `rules/standards/principles.md`.
- Delete scratch files and test artifacts you created; note the cleanup.
- Apply `references/notes.md` → PENDING; other follow-ups only if they emerged from this task.
- **Hostile-reviewer reread**, then `references/notes.md` → The artifact gate as the last check before sending.

## Gotchas

- Time-box research: one round plus one follow-up; a third needs a stated reason; two fruitless lookups = stop.
- Aggregate output is a candidate list; open each grep/scanner/subagent hit first, because a raw count is costume rigor.
- Failed edit: re-read, adjust the match, retry once, widen, full rewrite last (say why); never retry verbatim.
- Unless told to, never commit/push, weaken or fake a check, touch secrets/env, add a dependency; stay in scope.

## Modes

**plan** — Steps 0–3, then stop: classification, done + verification, cited evidence, one recommendation with
alternatives dismissed in a line each. Touch no file. Shape: `agents/Plan.md`.

**report** — apply Step 6 to the answer you were about to send, and send the rewrite.
