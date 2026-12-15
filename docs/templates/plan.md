---
schema: 1
id: YYYY-MM-DD-<slug>
title: <Title of the change>
created: YYYY-MM-DD
snapshot: <git-sha>
repo: claude-code
flow: code
route:
  pool: auto
  tier: standard
  runner: cli
gate: go build ./... && go vet ./...
---

# Plan: <Title of the change>

Suggested slug: `<slug>`

Date: `YYYY-MM-DD`. Snapshot: `<git-sha>` (line numbers are from this commit; symbol names are the contract).
Resolved via `claude-code paths plans` (`PLANS_DIR` for finished plans in `plans/<repo name>/YYYY-MM-DD-<slug>.md`,
`PLAN_DRAFTS_DIR` for drafts in `plans/<repo name>/drafts/`).

## Context

**Goal.** What the owner asked for, in their words, and the rulings or decision IDs (`D1`, `D2`) it rests on.

**Out of scope.** What this plan leaves untouched and where that work belongs instead.

**Target shape, checked against the code.** Every assumption the design relies on, verified with `claude-code graph`
or `file:line` citations:

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| `<assumption the design requires>` | `Holds` / `**Wrong**` / `Partly` | `<claude-code graph callers|impact output or file:line>` |

**Approaches.**

- `DECISION:` `<chosen approach>` — why it wins (minimal surface, respects `internal/assets/layers.toml`, safe after
  every wave).
- `Rejected:` `<alternative>` — the concrete reason it loses.

## File map (when moving, splitting, or creating files)

| File | Layer (`layers.toml`) | Action | Symbols / Role |
| --- | --- | --- | --- |
| `internal/<layer>/<pkg>/<file>.go` | `<rank> <layer>` | create / modify / remove | `<exported types and functions>` |

## Interface (when adding or changing exported APIs)

| Symbol (`sym:<pkg>.<Name>`) | Signature | Replaces / Callers (`graph callers`) |
| --- | --- | --- |
| `sym:internal/<pkg>.<Func>` | `Func(ctx context.Context, ...) (..., error)` | `<existing site or new capability>` |

## Phases

Every wave and lane runs this static gate before landing:

```bash
set -o pipefail
go build ./... && go vet ./...
```

### Phase 0 — Baseline capture (no commit)

**Files:** none tracked (`/tmp/<slug>/`).
**Change:** capture `claude-code graph stats`, `claude-code graph check`, `claude-code graph split <scope> --format json`,
and the current output of each read-only command touched by the plan.
**Verify:** later phases compare against `/tmp/<slug>/` to confirm expected deltas and zero unintended drift.

### Phase 1 — <Verb> <object>

**Files:** `internal/<pkg>/<file>.go:10-60` (modify), `internal/<pkg>/<new>.go` (create).
**Today:** current behaviour with `file:line` evidence.
**Change:** exact types, function signatures, and control flow to implement.
**Verify:** `go build ./... && go vet ./...` and `claude-code graph check` (zero unwaived violations).
**Head verify (main session):** live check `<command>` -> expected output, plus a negative control that fails on the
unedited behaviour.

## Waves

Computed with `claude-code graph split <paths> --by layer --format json` (`intra_wave_edges: 0`; packages in the same
wave never import each other, and `depends_on` points only to earlier waves):

| Wave | Orders | Layer / Rank | Owned paths (`owns`) | Depends on | Verify (`command -> proof`) |
| --- | --- | --- | --- | --- | --- |
| 1 | `1.1`, `1.2` | `1 core`, `2 store` | `internal/core/...`, `internal/store/...` | none | `go build ./... && go vet ./...` -> exit 0 |
| 2 | `2.1` | `6 tools` | `internal/tools/...` | `1.1`, `1.2` | `claude-code graph check` -> `0 violations` |

## Leaf rules

- Edit only the paths listed in your task block's `owns:`.
- Keep functions `<= 50` lines, files `<= 1200` lines, imports `<= 25`, nesting `<= 4`, and one-line why-comments
  `<= 120` chars (`rules/quality.md`).
- Run `go build ./... && go vet ./...` and `claude-code graph check`, then execute the phase's live check on real input
  (`archive/2026-12-04-rulings.md`).
- Hand back `status`, `summary`, `files`, `verify`, `changes`, `subtree_index` (with verified `[file:symbol]`
  citations), and `unfixed` (`UNFIXED: none`).

## Risks

| Risk | Catcher |
| --- | --- |
| `<what could go wrong>` | `<live check or claude-code graph check rule that catches it>` |

## Notes

- Run single-pass diff review (`claude-code review run` / `docs/reference/review.md`) over each lane diff before
  landing via the speculative merge train (`claude-code worktree land` / `docs/reference/workflow.md`).
- Memory upkeep (`hooks/remember` / `claude-code memory reindex`) indexes durable decisions after landing.

## Decisions

Every owner choice lives here as a checkbox item with a fenced `yaml` block (`options`, `recommended`, `blocks`,
`answer`). Phases and task blocks reference decisions by `D<n>`.

- [ ] D1 — <Question requiring an owner decision>

  ```yaml
  options:
    a: "<Option A: behaviour, tradeoffs, and measured counts>"
    b: "<Option B: behaviour, tradeoffs, and measured counts>"
  recommended: a
  blocks: ["2.1"]
  answer: ""
  ```

**Approval stop 1:** Context and Decisions are approved before expanding full task detail when a decision is open.

## Tasks

Each task line uses `- [ ] <OrderKey> — <title>` (`- [x] <OrderKey> — <title> (<sha>)` when landed, `— IN_PROGRESS`
while active) followed by one fenced `yaml` block decoded strictly into a task (`id`, `title`, `owns`, `after`,
`blocked_by`, `gates`, `agent`, `tier`, `route`, `status`, `hold`, `flow`, `verify`, `findings`, `brief`, `manual`,
`inline`, `sha`, `reason`).

- [ ] 1.1 — <Add foundational types or store primitives>

  ```yaml
  owns:
    - internal/core/<pkg>/
  route:
    agent: claude
    tier: standard
    runner: cli
  verify: go build ./... && go vet ./internal/core/...
  ```

- [ ] 1.2 — <Implement isolated sibling package>

  ```yaml
  owns:
    - internal/store/<pkg>/
  route:
    agent: claude
    tier: standard
    runner: cli
  verify: go build ./... && go vet ./internal/store/...
  ```

- [ ] 2.1 — <Wire tool and CLI verb>

  ```yaml
  owns:
    - internal/tools/<pkg>/
    - internal/cli/<verb>.go
  after: ["1.1", "1.2"]
  gates: ["D1"]
  route:
    agent: claude
    tier: deep
    runner: cli
  verify: go build ./... && go vet ./... && claude-code graph check
  ```
