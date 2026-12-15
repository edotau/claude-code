# Brainstorm: stress-test an idea

Use it for an idea with no plan yet ("brainstorm", "half-baked idea", "stress-test this idea"). The output is a
concept file and a list of settled findings that the `Plan` agent (`agents/Plan.md`) turns into a plan.

## Ask the owner first

1. What is the problem, and who feels it?
2. Who or what consumes the result (a person, a hook, an agent, another command)?
3. What are the hard constraints?
4. What is out of scope?
5. How is it handled today, and why does that fail?
6. How will success be measured?

Answers the code or the memory bank can give are not questions: read them first (`claude-code graph symbol <name>`,
`claude-code memory recall <terms>`) and ask only about intent.

## The concept file

Write the answers to a draft in the drafts directory (`claude-code paths plans` prints it) with six headings:
Problem, Consumer, Constraints, Out of scope, Today, Success. Name it `YYYY-MM-DD-<slug>.md`. A missing heading means
the idea is not ready for a review.

## Lenses

Review the concept once per lens, as a fresh reader who has only the file. Run them as separate passes, or hand each
to a reviewer with `claude-code agents dispatch`; every lens corrects the file and lists
its findings.

| Lens | Question it asks |
| --- | --- |
| Contrarian | What if the problem is mis-stated or not worth solving? |
| Simplifier | What is the smallest thing that meets Success? Which part can be dropped? |
| Existing | What in the code graph, the memory bank or a vendor tool already does this? |
| Failure | How does it fail, and who finds out first? |
| Cost | What does it add to run, maintain and explain? |

Check the Existing lens with evidence: `claude-code graph symbol`, `claude-code graph dependents` and
`claude-code memory recall`. A lens that finds nothing says so in one line.

## Triage and hand-off

Settle each finding as fix (change the concept), contest (cite `file:line` or a source) or escalate (an owner
decision with your recommendation). Do not raise a settled finding again. Then give the concept file and the settled
findings to the `Plan` agent, which files the dated plan in `docs/templates/plan.md` shape.
