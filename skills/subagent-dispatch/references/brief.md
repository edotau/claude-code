# Brief template and worked brief

A brief stands alone: the leaf starts cold, sees none of your conversation, and may be replaced mid-task by a
takeover that sees only the files and the prior's partial output. Write it so either reader can finish the work.

## Template

```markdown
Role: <author | reviewer | researcher | planner | orchestrator | repair>
Lane: <lane name>, worktree <absolute path>, branch <branch>

Goal: <the change, one or two sentences, and why it is wanted>

Owned paths (edit only these):
- <path or directory>

Context:
- <file:symbol the leaf must read first>
- <recalled note or decision that applies>

Already ruled out:
- <approach> — <why it was rejected or what was checked>

Done check:
- `<command>` exits 0 and prints <expected output>.

Working notes:
- Write each edit to disk as you make it; print one progress line between long steps.

Report:
- A final JSON object: {"status": "DONE|DONE_WITH_CONCERNS|NEEDS_CONTEXT|BLOCKED", "summary": "...",
  "files": [...], "verify": ["<command> -> exit <n>: <one line of output>"], "unfixed": [...]}
- Then the last line: UNFIXED: none  (or UNFIXED: <item>; <item>)
```

Roles are the brief roles in `internal/core/subagents` (`BriefRole`). A reviewer brief says `read-only` in place of
owned paths and names the diff range.

## Worked brief

```markdown
Role: author
Lane: w3-exec-limit, worktree <home>/worktrees/<repo name>/w3-exec-limit, branch worktree-w3-exec-limit

Goal: the takeover preface in internal/dispatch/exec should name the hop that was cut off, so a successor
knows which route stalled before it picks the same one again.

Owned paths (edit only these):
- internal/dispatch/exec/takeover.go

Context:
- internal/dispatch/exec/takeover.go:preface builds the text; internal/dispatch/exec/record.go:hopPlan records
  every hop tried on the Dispatch record as Plan.Hops.
- internal/core/subagents/dispatch.go:Dispatch is the record type; do not change it.

Already ruled out:
- Adding a field to Dispatch: the record schema is shared with other readers; the hop list is already there.
- Re-reading the events file: the record carries the plan, and the preface must stay small.

Done check:
- `go build ./... && go vet ./internal/dispatch/exec` exits 0.
- `git status --short` lists only internal/dispatch/exec/takeover.go.

Working notes:
- Write each edit to disk as you make it; print one progress line between long steps.

Report:
- A final JSON object with status, summary, files, verify (each command with its exit code), unfixed.
- Then the last line: UNFIXED: none  (or UNFIXED: <item>; <item>)
```

## What to leave out of a brief

- The route, model or profile: they travel with the dispatch request, not the brief text.
- Instructions the leaf cannot act on (landing, merging, other lanes' files).
- Long pasted file contents: name `file:symbol` and let the leaf read it.
