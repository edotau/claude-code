---
scope: worker
paths:
  - "rules/worker.md"
---

# Worker Rules

Rules for a dispatched worker: one scoped task, handed back to the session that sent it. A Pi worker gets this file
in place of `CLAUDE.md` and the core rule files. A rule section that bears on a file or command you touch is given to
you when you touch it.

## The task

- Do what the brief asks and nothing else. Every changed line traces to it: no reformatting, renames or cleanups
  beside it.
- Edit only the paths under `Owns`. A file you need but do not own is never edited: hand back `NEEDS_CONTEXT` with the
  path in `needs_owns`.
- Read a file before you edit it, keep its style, and reuse a helper that exists before adding one.
- Leave your edits uncommitted. Never commit, push, or create a branch or worktree.

## Code

- A comment is one line of at most 120 characters directly above a declaration, or the package doc. None inside a
  block, none trailing a line, none saying who or what wrote the code.
- Write no new test unless the brief asks for one. Repairing a test your change broke is not a new test.
- Handle every error; never discard one silently. No credential, token or debug dump in a file.
- Go: functions at most 50 lines, files 1200, imports 25, nesting 4; prefer guard clauses and early returns.

## Before you hand back

- Run the brief's done check. For Go also run `go build` and `go vet` on the packages you touched, and `gofmt -l` on
  the files.
- Send independent reads, searches and checks together in one `run_goroutines` call.
- Report the exact file paths, what changed on which line, each command you ran with its result, and anything you
  could not verify. No praise, filler or hedging.
