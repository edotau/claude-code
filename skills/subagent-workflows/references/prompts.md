# Dispatch Prompts

Templates for `../SKILL.md` → Phase 1 → Handoff contract. Paste each role's context into the brief; never make a
leaf rebuild the plan.

## Handoff contract details

**Brief (in)** — a fresh agent acts from it alone. It starts cold, sees none of this session, and may be replaced
mid-task by a takeover that sees only the files and the prior attempt's partial output.

- `Goal:` one outcome, and why it is wanted.
- `Owns:` exact files or directories the leaf may edit; everything else is read-only. A reviewer or scout brief says
  `read-only` instead.
- `Context:` `[file:symbol]` entry points, decisions, recalled notes (`claude-code memory recall <terms> --path <p>`)
  and the plan path. Name files; do not paste their contents.
- `Ruled out:` approaches tried or rejected and facts already checked, so the leaf does not repeat them.
- `Done check:` the command whose output proves the goal (`go build ./...`, `go vet ./<pkg>`,
  `claude-code graph check`, a CLI run on real input) and what correct output looks like.
- `Working notes:` write each edit to disk as it is made, and print one progress line between long steps (see
  `agent-runtime.md` → Supervision for why).
- State what to report on a missing credential, a red check, an unowned file or a missing dependency.
- Leave the route out of the brief: agent, model, tier, effort and runner travel as `agents dispatch` flags. Right-size
  `--tier` (`fast` for mechanical/read-only work, `standard` for edits) and batch small related checks into one brief.

**Report (out)** — the brief asks for a final JSON object with the `Handback` fields of `internal/core/subagents`:

```json
{"status": "DONE", "summary": "...", "files": ["..."], "verify": ["go vet ./internal/x -> exit 0"],
 "unfixed": [], "diff_stat": "1 file, +12 -3",
 "changes": [{"file": "internal/x/y.go", "line": 40, "what": "...", "assumption": "..."}],
 "subtree_index": [{"path": "internal/x", "summary": "...", "interface": ["[y.go:Open]"], "invariants": [],
                    "key_files": ["y.go"], "side_effects": []}]}
```

`status` is one of `DONE`, `DONE_WITH_CONCERNS` (resolve before review), `NEEDS_CONTEXT` (return to the main session
with the question) or `BLOCKED` (something must change first; never resend unchanged). The last line after the JSON is
`UNFIXED: none` or `UNFIXED: <item>; <item>`, the same text `Handback.Footer` renders. Scratch files go in a
temporary directory the leaf removes before it reports.

**Ownership** — one writer per file, split by directory, not by topic. One package parallelizes when each leaf creates
its own new file and reports its API; the main session makes the integration edit.

## Checking a return

Never accept a self-report. For each return:

1. Read the record (`claude-code agents status --format json`, or the record file): `status`, `error_kind`,
   `limit`, `abilities`, `changed`, `children_running` (`agent-runtime.md` → Records).
2. Read the diff yourself: `git -C <lane> status --short` and `git -C <lane> diff`. Every changed path must sit
   inside `Owns:`; anything outside is a finding.
3. Re-run one claim from `verify`, usually the done check, in the lane; record the command, exit code and output.
4. `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`, `BLOCKED`, a non-empty `unfixed`, or a `failed` attempt with partial work
   goes back out: a narrower brief, a successor that continues from the files, or finish it in the main session.

## Templates

Templates list only their own lines; every brief also carries the Report (out) block above. Reviewers inspect the
artifact, never the report about it.

### Implementer

```markdown
Goal: implement <name>: <complete requirements>.
Plan task: <plan path> <task id>; omit with no plan
Lane: <lane name>, worktree <absolute path>
Owns: <files>. Do not edit others: other leaves are in this package at the same time.
Context: <files, dependencies, prior decisions>
Prior art: <web-explorer findings for a new utility or dependency, or "nothing found">
Ruled out: <approach> — <why>
Done check: `<command>` exits 0 and prints <expected>.
Method: skills/problem-solving/SKILL.md
Working notes: write each edit to disk as you make it; print one progress line between long steps.
```

### Researcher / scout

```markdown
Goal: answer <question> (or map subtree <dir>) for <caller requirement>. Read-only.
Context: <facts already established>; do not re-derive them. Sources: <primary sources>; web: skills/web-explorer.
Scout protocol: references/package-contracts.md (graph split/chunks/symbol, declaration-boundary chunks,
contracts first, then entry points, then source; [file:symbol] citations).
Budget: <minutes or requests>; stop there and return what you have.
On a tool or auth failure, report the tool and the redacted error; no unchanged retry. After a 404, search for the
real link, never guess.
Return: the Handback object, with index entries per subtree read ([file:symbol] or None).
```

### Spec reviewer

```markdown
Specification: <requirements and acceptance criteria>. Read-only.
Scope: <base..head>; `claude-code review diff <base>..<head> --context` lists the files, patch id and graph context.
Find: missing or misread requirements; unrequested behaviour or scope; completion claims the diff does not support.
No style review. Return SPEC_COMPLIANT with brief evidence, or SPEC_ISSUES with file:line findings.
```

### Code quality reviewer

```markdown
Run `claude-code review run --base <b> --head <h> --author-family <family>`: static pre-pass + parallel other-family
reviewers, a ledger of findings and a verdict. Do not attach the implementer's report.
Only issues this change introduced. Return SHIP | FIX REQUIRED | BLOCK first, then CRITICAL / HIGH / MEDIUM / LOW
findings with file:line and a fix (`skills/evaluate-code/SKILL.md`).
```

### Plan reviewer

```markdown
Review plan <plan path> against spec <spec path> using an other-family reviewer (e.g. `agents/codex.md` per
`skills/evaluate-code/references/audits.md#plan-audit`). Read-only.
Check each task's owns, dependencies and verify command against the tree; `claude-code plan ready <plan>` must list
the first wave. Return the verdict first.
```

### Lane leaf

```text
Plan task: <plan path> <task id>
Goal: <task line, verbatim>. Edit only: <owned files>. Scratch: a temp dir you delete when done.
Done when: <cheap check> passes and <live check> shows <expected>.
Return also: files changed, commands with exit code and cwd, anything outside your files.
```

## Worked brief

```markdown
Goal: the takeover preface in internal/dispatch/exec should name the hop that was cut off, so a successor knows
which route stalled before it picks the same one again.
Lane: w3-exec-limit, worktree <home>/worktrees/<repo name>/w3-exec-limit
Owns: internal/dispatch/exec/takeover.go
Context:
- internal/dispatch/exec/takeover.go:preface builds the text.
- internal/dispatch/exec/record.go:hopPlan records every hop tried on the record as plan.hops.
- internal/core/subagents/dispatch.go:Dispatch is the record type; do not change it.
Ruled out:
- A new field on Dispatch: other readers share the record schema, and the hop list is already there.
- Re-reading the events file: the record carries the plan, and the preface must stay small.
Done check:
- `go build ./... && go vet ./internal/dispatch/exec` exits 0.
- `git status --short` lists only internal/dispatch/exec/takeover.go.
Working notes: write each edit to disk as you make it; print one progress line between long steps.
Report: the Handback JSON object, then UNFIXED: none (or UNFIXED: <item>; <item>).
```
