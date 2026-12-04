---
name: memory-upkeep
description: >-
  Synchronize the shared Markdown memory bank with state/memory/memory.db, audit stale codegraph citations, extract
  session learnings, and render the repo-sectioned MEMORY.md index without splitting notes by length. Use when running
  memory upkeep, reindexing notes, or auditing stale code links.
schema: 1
inputs:
  repo:
    type: string
    default: claude-code
    description: Active repository scope for doc_scopes and recall
  mode:
    type: string
    default: reflect
    enum: ["reindex", "reflect", "meditate"]
    description: Upkeep mode to execute
  write_index:
    type: bool
    default: true
    description: Atomically write memory/MEMORY.md after reindexing
route:
  pool: auto
  tier: standard
  runner: cli
writes:
  - "memory/**"
uses:
  - cli:graph
  - cli:rg
metadata:
  scope: global
  paths:
    - "memory/**"
    - "internal/bank/**"
    - "internal/core/memo/**"
    - "skills/memory-upkeep/**"
  version: "1.0.0"
---

# Memory Upkeep (`memory/` + `state/memory/memory.db`)

Keep the single shared `memory/` bank and its co-primary SQLite store (`state/memory/memory.db`) synchronized. Hooks
(`hooks/remember`) trigger these stages automatically on session start, edits, and session stop; this workflow runs the
same pipeline on demand.

## When to use

- Running manual `reindex`, `reflect`, or `meditate` upkeep over `memory/` and `state/memory/memory.db`.
- Auditing `pkg:`, `file:`, `sym:`, and `[[wikilink]]` citations against `claude-code graph` (`claude-code memory stale`).
- **Not for:** splitting long topic notes — notes are never split by line count or length.

## Workflow

### Step reindex: Sync memory notes and SQLite doc_scopes

Scan `memory/` (`principles/`, `codebase/`, `feedback/`, `notes/`, `techdebt/`, and top-level bank files), update
`docs`, `docs_fts`, `links`, and `doc_scopes` in `state/memory/memory.db`, and preserve moved file rows via
`ON UPDATE CASCADE`.

```yaml
key: reindex
kind: builtin
use: memory.reindex
output:
  scanned: int
  indexed: int
  unchanged: int
  index_written: bool
```

### Step stale: Check code citations against the codegraph

Resolve every `pkg:`, `file:`, `sym:`, and `[[note]]` link in `state/memory/memory.db` against `core/graph.Resolver`
and report broken targets (report-only, R40).

```yaml
key: stale
kind: builtin
use: memory.stale
needs: [reindex]
output:
  stale_count: int
  stale_links: "[]StaleLink"
```

### Step reflect: Extract durable learnings into topic notes

When `inputs.mode == "reflect"`, capture durable decisions, codebase gotchas, and owner feedback into one-topic-per-file
Markdown notes with YAML frontmatter (`name`, `description`, `metadata.type`, `metadata.about`) and `[[wikilinks]]`.

```yaml
key: reflect
kind: agent
performer: worker
needs: [reindex, stale]
when: inputs.mode == "reflect"
input_from:
  stale: stale.stale_links
owns: ["memory/**"]
output:
  written: "[]path"
  scopes: "[]string"
check: [schema, cites, links, owns]
```

### Step meditate: Consolidate duplicates and refresh MEMORY.md

When `inputs.mode == "meditate"`, fold exact duplicate notes, repair or flag stale code citations from `stale`, and
rotate `sessionHistory.md` overflow to `memory/archive/` without ever splitting a note by length.

```yaml
key: meditate
kind: agent
performer: worker
needs: [reindex, stale]
when: inputs.mode == "meditate"
input_from:
  stale: stale.stale_links
owns: ["memory/**"]
output:
  merged: "[]path"
  archived: "[]path"
check: [schema, cites, links, owns]
```

### Step publish-index: Render repo-sectioned MEMORY.md index

Project `docs` + `doc_scopes` from `state/memory/memory.db` into `memory/MEMORY.md` grouped by `## Global` and
per-repository sections (`## claude-code`, `## <repo>`) so Claude Code's native memory loader reads one clean index.

```yaml
key: publish-index
kind: builtin
use: memory.index
needs: [reflect, meditate]
when: inputs.write_index == true
output:
  file: path
  changed: bool
```

## Verify

- `claude-code memory reindex --format json` exits 0 and reports `index_written`.
- `claude-code memory stale` exits 0 and lists any broken `pkg:`, `file:`, `sym:`, or `[[note]]` links.

## Report

- State `indexed`, `unchanged`, `moved`, `removed`, `stale_count`, and any notes written or merged under `memory/`.

## Gotchas

- Never split a note because it grew past 50 lines — owner ruling (2026-12-04) forbids length-based note splitting
  because fragmenting one topic across files breaks recall and wikilink context.
- Never hand-edit `memory/MEMORY.md` — `claude-code memory index --write` (and `hooks/remember`) regenerates it
  atomically from `state/memory/memory.db`.
