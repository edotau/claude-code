---
when: writing, repairing, or scoping tests across any language
scope: global
paths:
  - "**/*_test.go"
  - "**/test_*.py"
  - "**/*_test.py"
  - "**/*.test.ts"
  - "**/*.spec.ts"
  - "**/tests/**"
  - "**/testdata/**"
---

# Testing Guidelines

## Run it first

**Run the change on its real surface (verb, hook, endpoint, make target) with real input**, and show it compiles
(`go build ./...`, `go vet ./...`), before any test is added or repaired (`rules/quality.md` → Verification Order).
A bug fix's live run is the RED: reproduce it, state the root cause, fix, re-run the same command.

File names, what a test must satisfy, worktree runs and triage are reference:
[docs/reference/testing.md](../docs/reference/testing.md). Scan entries: [docs/reference/scan.md](../docs/reference/scan.md).

## New tests wait for the owner

Write no new test during a task. Ask to add one only after the code is complete. Repairing an existing test that an
intentional change broke is not new testing: update the expectation against behaviour, never delete or skip an
assertion.
