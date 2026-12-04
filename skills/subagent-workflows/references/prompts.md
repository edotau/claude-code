# Dispatch Prompts

Templates for `../SKILL.md` → Phase 1 → Handoff contract (same fields); paste each role's context, never make it
rebuild the plan. `Agent: in-context` = the leaf does it itself.

## Handoff contract details

**Brief (in)** — a fresh agent can act from it alone (the CLI starts cold and cannot see this session):

- `Objective:` one outcome. `Agent:` the work agent; omit for the selected type, `in-context` for direct work; keep
  it consistent with the type (no hidden relay). The hook reads `Agent:` only before the first blank line.
- `Model:` is not parsed by the hook: put overlay `model` on the carried ask
  (`agents dispatch --carry --overlay '{"agent":"<a>","model":"m"}'`).
- `Owns:`, `Method:`, `Verify:`, `Acceptance:` are conventions, not routing hooks. `Mode: read-only review` before the
  first blank line is parsed by `safety-scan` and blocks ordinary detected edit/shell filesystem writes (`hooks.md` →
  safety-scan). `Task:` identifies a plan task for the hook's slot claim (`Task: Phase W.k`): the hand-back then queues
  its `verify:` check. `Tier: fast|standard|deep|frontier` (own line) sets the task tier that picks an unpinned run's
  model (`agent.TaskTier`); without it the wording decides. A gate-run leaf that only reports carries `Tier: fast`.
- `Owns:` absolute paths and forbidden files; the report lists the files actually changed. `Method:` the skill.
  `Context:` evidence, decisions, plan path. `Constraints:` applicable rules and the shared-tree rule.
  `Verify:` a scoped static command; `Acceptance:` its observable outcome. Waves: `agents dispatch --waves <plan.md>`.
- A type with no agent file (`general-purpose`, `Explore`) gets no leaf rules: paste the `## Leaf rules` lines of
  `internal/assets/brief/brief.tmpl` (no foreground `sleep`, no git or `sudo` probes in `~/.claude`) into its brief.
- State what to report on a missing credential, a red gate, an unowned file or a dependency.
- `claude-code agents brief --task F --own P…` prints the brief: `Owned:`, mode, your task, the leaf rules and the
  reporting contract from `internal/assets/brief/brief.tmpl`; never restate that footer. Pipe it to `agents dispatch -`;
  `agents diff --verify <id>` reads `Owned:` back.
- Overlay `profile` leads then falls back unless `"fallback":"none"` pins it; carried asks carry the route as
  `--overlay '<object>'` (provider and profile together; an inherited `COWORKER_OVERLAY` carries caps and behaviour keys,
  never a route). Overlay keys: `rules/overlay.md`; `--remote` vs `--host`: `docs/reference/network.md`.

**Report (out)** — verdict of at most 8 lines: a review's verdict word, else one Status: `DONE` ·
`DONE_WITH_CONCERNS` (resolve before review) · `NEEDS_CONTEXT` (return to owner) · `BLOCKED` (change something; never
resend unchanged); then `Ran on:` (the `ask: ran on …` line; `self` only for `claude`, `Explore`, `Plan` or an
`Agent: in-context` brief), outcome per item, test or gate results, what needs a decision, and the report path. A
writable leaf writes the full report (root cause, before/after output, numstat, teeth proof, commands) to
`$(claude-code memory path reports YYYY-MM-DD-<name>.md)`; a `Mode: read-only review` leaf returns its full report and
typed result without edit/shell filesystem writes (or via a host-provided harness `report` tool) for main to persist.
Scratch files only under `/tmp/<job>/`, removed before reporting.

**Typed return** — every fan-out leaf (task-key brief, batch line, wave leaf, partition leaf) returns `wire.Handback`
(`internal/agent/wire/envelope.go`: status, summary, unfixed, tests, method, changes, `subtree_index`), checked by
`wire.HandbackSchema(writes)`; `changes` is required when the brief owns files. The text lives once, in the `handback`
define of `internal/assets/brief/brief.tmpl`. An explicit or stored overlay `outputSchema` replaces the default; a
schema miss gets one repair rerun, then status `partial`. Pi answers through its `handback` tool; Agent-tool subagents
end with the report, the `UNFIXED:` line and a fenced `json` block (`agents/claude.md`). A wave merges its leaves'
`subtree_index` (`wire.SubtreeIndex.Merge`) into its `state.json`, and the next wave's briefs get an `## Index` block
filtered to their owned paths. `wire.SubtreeIndexSchema` stays the standalone index schema.
Implementation leaves run no tests; report `tests: judged` for static checks, never `executed` without a test run.
**Ownership** — one writer per file, split by file not topic; one package parallelizes when each leaf creates its own
new file and reports its API surface; the manager makes the integration edit and owns decisions. Leaves remain
terminal (an external `ask` is allowed). Commit authority: `rules/workflow-tree.md` → Worktrees.

## Every brief adds

Add only the `Agent:` line (`in-context`, `pi`, or the selected type's work agent); `agents brief` emits the footer and
typed-return contract (`internal/assets/brief/brief.tmpl`).

Templates list only their own lines. Reviewers inspect the artifact, never the report about it.
Use Spec Reviewer and Code Quality Reviewer as lenses of the lane's review, after simplify.

## Implementer

```markdown
Objective: implement <name>: <complete requirements>.
Task: <plan task id; omit with no plan>
Context: <working directory, files, dependencies, prior decisions>
Prior art: <new utility/dependency: web-explorer findings or "nothing found">
Owns: <files>. Do NOT edit others — agents are in this package concurrently.
Acceptance: <testable outcomes>
Verify: `<scoped command>`
Method: ~/.claude/skills/problem-solving/SKILL.md (Steps 4-6)
NEEDS_CONTEXT before editing if unclear; this task only, minimally. Return also: files changed; verification; concerns.
```

## Researcher / Explore Scout

```markdown
Objective: answer <question> (or map subtree <dir>) for <caller requirement>.
Context: <facts already established, links supplied>; do not re-derive. Sources: <primary sources to prefer>; web: `skills/web-explorer/SKILL.md` (dispatch
with overlay `set` `TAVILY_API_KEY`).
Scout protocol: follow skills/subagent-workflows/references/package-contracts.md (rtk tree/deps/smart/read,
agents find --def, >1,500-line definition-boundary chunking, schemas→entry points→source order, [file:symbol] citations).
Budget: <requests or minutes>; stop at it and return what you have.
Tools: <exact tool names and auth state>. On an auth failure or denial, stop and report the tool and the redacted error
— no unchanged retry, no other tool around it. Links: after a 404, search for the real link, never guess.
Method: ~/.claude/skills/problem-solving/SKILL.md (Steps 0-2).
Return: the typed return (Handoff contract details), `subtree_index` entries per subtree read (`[file:symbol]` or `["None"]`).
```

## Spec Reviewer

```markdown
Specification: <requirements and acceptance criteria>.
Run as `claude-code <agent> review --round new --context <files>` (a ledgered round that attaches the spec and
context files and settled findings; never attach the implementer's report).
Scope: <base..head or changed files>. Find: missing or misread requirements; unrequested behavior or scope;
unsupported completion or test claims. No style review. Return SPEC_COMPLIANT with brief evidence, or SPEC_ISSUES
with file:line findings.
```

## Simplifier

```markdown
Simplify, report-only: run `claude-code review simplify --base <rev>` (detect-only; no edit flag).
Scope: base <rev>, head <rev>. May edit: none.
Return findings with file:line, what to simplify, the concrete change and its assumption; flag bugs separately.
In-place simplify belongs to round 1 of `claude-code review loop` (`quality.md` → Completion), not this leaf.
```

## Code Quality Reviewer

```markdown
Apply ~/.claude/skills/evaluate-code/SKILL.md's Lenses and Verdicts (performance lens on any hot path).
Objective: review <summary>. Scope: base <rev>, head <rev>, files <list>.
Run as `claude-code review loop --base <rev>` (ledgered; it picks 2 to 3 other-family reviewers and carries the
settled list; never attach the implementer's or simplify report).
Only issues this change introduced (complexity is the simplify lane). Return SHIP | FIX REQUIRED | BLOCK first, then
CRITICAL / HIGH / MEDIUM / LOW findings with file:line and a fix.
```

## Plan Reviewer

```markdown
Review plan <PLAN_PATH> against spec <SPEC_PATH> by `~/.claude/skills/evaluate-code/references/task-review.md` →
Plan review. Return its verdict first.
```

## Lane leaf

```text
Task: <plan task id>
Objective: <checklist line, verbatim>. Edit only: <owned files>. Scratch: /tmp/<job>/; delete it when done.
Done when: <cheap check> passes and <live check> shows <expected>.
Return also: files changed, commands with exit
code and env (cwd, CLAUDE_CONFIG_DIR), anything outside your files.
```
