# Plan: Unified Memory, Codegraph and Brain Vault

Suggested slug: memory-codegraph-brain

Date: 2026-12-04. Status: draft (listed in `plans/README.md` under "Still to come").

Rebuild rulings that bind this design (see [2026-12-04-rulings.md](2026-12-04-rulings.md) and
[2026-12-04-directory-structure.md](2026-12-04-directory-structure.md)):
- **Directory & native format:** notes live in `memory/` in Claude Code's native memory layout (`MEMORY.md` index of
  one-line pointers, one file per note with YAML frontmatter `name`, `description`, `metadata.type`, and `[[name]]`
  links) so Claude Code's native loader reads it directly without translation.
- **No splitting by length:** one topic per file and bullets over prose stand; notes are NEVER split by a line cap.
- **Automated by hooks:** session-start index injection, prompt/dispatch recall, post-run reflection/writing,
  `MEMORY.md` index regeneration, graph re-indexing, broken-code-citation reporting, and periodic prune/distil are all
  hook-driven (with manual CLI verbs beside them).
- **One linked graph:** memory notes and code symbols resolve against each other seamlessly.
- **No new restrictions (R40):** stale citations and orphan notes are reported, never blocked.

## Context

Three systems described in separate documents overlap on one question: *"Given the code I am touching right now, what
decisions, gotchas, principles and past failures apply — and which of those notes went stale when the code changed?"*

| System | Plan | What it knows | What it lacks alone |
| --- | --- | --- | --- |
| **Codegraph** | [2026-12-04-codegraph.md](2026-12-04-codegraph.md) | `pkg:`, `file:`, `sym:` nodes; exact calls, imports, implements, co-change, layers | Why a design choice was made, owner preferences, operational gotchas |
| **Memory store** | [2026-12-04-schema-memory-hooks.md](2026-12-04-schema-memory-hooks.md) | SQLite FTS5 + RRF recall + recency decay + `LinkRef` (`pkg:`, `file:`, `sym:`, `entry:`) | Native `[[wikilink]]` graph traversal, principle/reflection lifecycle, codegraph live staleness |
| **Brain vault** | [2026-12-04-reference-noodle-brain.md](2026-12-04-reference-noodle-brain.md) | `[[wikilinks]]`, principles, reflect / meditate / ruminate upkeep, auto-indexed root | Typed frontmatter for Claude Code native loader, SQLite recall scoring, code symbol resolution |

This design unifies them into **one linked graph** without coupling `tool/codegraph` and `memory` into a cycle.

## 1. Source of truth and layout (`memory/` + `state/memory/memory.db`)

**Decision (owner, 2026-12-04: single shared bank on disk; SQLite tracks paths, repos, projects, keywords and links —
Markdown files are not the only source):**

- **One shared `memory/` directory on disk:** all notes, principles, feedback, handoffs and bank files go into the
  same `memory/` folder across workspaces (no per-repo directory splits, avoiding `~` vs `~/.claude` drift).
- **`state/memory/memory.db` (SQLite, `user_version = 1`) is a co-primary structured store, not a throwaway cache:**
  it holds what plain Markdown does not cleanly carry — exact file-path tracking across moves, `repo` / `project` /
  `keyword` scope links (`doc_scopes` table), typed code and orchestration edges (`links` table), `EntryID` stability,
  FTS5 search, recall weights, `last_access`, supersession chains, and candidate/job tables.
- **Split logic lives in SQLite, not folders:** SQLite joins `docs` + `doc_scopes` (`repo`, `project`, `keyword`) +
  `links` (`pkg:`, `file:`, `sym:`) to:
  1. Generate `memory/MEMORY.md` divided into **per-repo / per-project sections** (`## Global`, `## claude-code`,
     `## <other-repo>`) so Claude Code's native loader reads one clean, partitioned index from the single bank.
  2. Scope and boost `memory.Recall` by active `repo`, `project`, `keywords` and touched `codegraph` nodes without
     hiding global preferences.
- **Bidirectional sync with Markdown:** outside hand-edits to any file in `memory/` are imported into `memory.db`
  (preserving its SQLite-owned `doc_scopes`, `links` and weights); `Remember(Batch)` writes through `memory.db` and
  exports the updated Markdown atomically.

**Additional SQLite scope table (beside `docs`, `entries`, `links`, `entries_fts`, `candidates` from
[2026-12-04-schema-memory-hooks.md](2026-12-04-schema-memory-hooks.md)):**

```sql
-- Tracks repo, project and keyword associations per doc/entry in the single shared bank.
CREATE TABLE doc_scopes(
  doc        TEXT NOT NULL REFERENCES docs(path) ON DELETE CASCADE,
  scope_kind TEXT NOT NULL CHECK(scope_kind IN ('repo','project','keyword')),
  scope_val  TEXT NOT NULL,                -- e.g. 'claude-code', 'insilico-suite', 'databricks-proxy'
  source     TEXT NOT NULL CHECK(source IN ('frontmatter','cwd','codegraph','manual','reflect')),
  at         TEXT NOT NULL,
  PRIMARY KEY(doc, scope_kind, scope_val)
);
CREATE INDEX doc_scopes_lookup ON doc_scopes(scope_kind, scope_val);
```

```text
memory/
├── MEMORY.md                  # generated by hook on every edit: one-line pointers grouped by folder
├── principles/                # standing engineering principles (brain idea, native frontmatter)
├── codebase/                  # project/package gotcha notes (linked to pkg:/file:/sym:)
├── feedback/                  # owner corrections and preferences (metadata.type: feedback)
├── notes/                     # general reference and decision notes
├── techdebt/                  # one file per area (R3; never tests, R39)
├── handoffs/                  # session / compact / topic handoffs
├── reports/                   # dated review / research / audit reports
├── archive/                   # rotated sessionHistory / decisionLog entries
├── activeContext.md           # rolling focus, open questions, blockers, next steps
├── progress.md                # rolling status
├── decisionLog.md             # dated decisions with <!-- id:xxxxxxxx -->
├── conventions.md             # learned conventions with <!-- id:xxxxxxxx -->
└── sessionHistory.md          # recent sessions (rotated to archive/)
```

**Note format (native Claude Code + brain links, no length split):**

```markdown
---
name: proxy-opencode-layering
description: Warm opencode server pool lives in driver/opencode (rank 7), never inside proxy (rank 5)
metadata:
  schema: 1
  type: codebase               # principle | codebase | feedback | decision | convention | reference | techdebt | handoff | report
  id: 3f9a1c04                 # 8-hex EntryID, Go-minted on first index
  pinned: false
  created: 2026-12-04T09:00:00Z
  modified: 2026-12-04T09:00:00Z
  origin_session: 805154aa-4c5c-4edb-b904-171e5cd35cfa
  about:
    - pkg:internal/driver/opencode
    - pkg:internal/proxy/server
    - sym:internal/core/servers.LeaseManager
---

# Warm opencode pool layering

- Keep the warm `opencode serve` pool in `internal/driver/opencode` (rank 7), injected via `core/servers.LeaseManager`.
- See also [[layer-rules]] and [Codegraph plan](../plans/2026-12-04-codegraph.md).
```

- **Links supported:** both `[[note-name]]` (resolved by note stem, then relative path inside `memory/`) AND standard
  Markdown links AND typed `about:` / inline backticked `pkg:`, `file:`, `sym:` references.
- **No length cap / no splitting:** a topic stays in one file regardless of line count (`2026-12-04-rulings.md`).

## 2. How Codegraph and Memory link without a layer cycle

In [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md), `internal/tool/codegraph` and
`internal/memory` both sit at **rank 6** (`within = "isolated"`), so neither imports the other directly.

**The shared contract lives at rank 1 (`internal/core/graph`):**

1. **Byte-equal IDs:** `graph.NodeID` (`pkg:<dir>`, `file:<path>`, `sym:<pkg>.<Name>`) and `memo.LinkRef` use the
   exact same strings. Notes get `note:<stem>` (and bank entries `entry:<8hex>`).
2. **Narrow interfaces in `core/graph` and `core/memo`:**
   - `graph.Resolver`: `Resolve(ctx, root, ref string) (Node, bool)` and `Impact(ctx, root, targets []string, depth int) ([]NodeID, error)`
   - `memo.NoteIndex`: `NotesFor(ctx, refs []string) ([]NoteSummary, error)` and `AllCodeRefs(ctx) ([]NoteCodeRef, error)`
3. **Composition at rank 10/11 (`hooks/`, `ops/`):** `hooks` and `ops` pass `codegraph.Index` (as `graph.Resolver`)
   into `memory.Recall` and `memory.CheckStale`, and pass `memory.Store` (as `memo.NoteIndex`) into `graph` queries
   that ask `--with-notes`. Zero sideways imports at rank 6!

```mermaid
flowchart LR
  subgraph L1["rank 1: core"]
    CG["core/graph (NodeID, Resolver)"]
    CM["core/memo (EntryID, LinkRef, NoteIndex)"]
  end
  subgraph L6["rank 6: isolated siblings"]
    G["tool/codegraph (implements Resolver)"]
    M["memory (implements NoteIndex)"]
  end
  subgraph L10["rank 10-11: hooks & ops"]
    H["hooks (recall, post-edit, stop, session-start)"]
    O["ops (doctor, graph+memory queries)"]
  end
  G --> CG
  M --> CM
  M --> CG
  H --> G
  H --> M
  O --> G
  O --> M
```

## 3. Bidirectional queries unlocked by the unified graph

| Query | How it works | Who calls it |
| --- | --- | --- |
| **Code-scoped recall** ("I am editing `internal/proxy/server/lease.go`") | `codegraph` expands `file:` → owning `pkg:` + 1-hop `dependencies`/`dependents` → `memory.Recall(Scope{Linked: refs})` returns notes linked to those exact packages/symbols, boosted in RRF alongside keyword + recency | `memory-recall` hook (prompt), `dispatch-effort` hook (brief `Owned:` paths), `guidance-path` |
| **Note-augmented impact** (`graph impact --with-notes <sym>`) | `codegraph` computes blast radius (`Hits`), then joins `NoteIndex.NotesFor(hitIDs)` so the caller sees both affected callers AND the gotchas/decisions governing them | `claude-code graph impact --with-notes`, `flow/review` context builder |
| **Stale citation detection** (`memory stale` / `doctor memory`) | `memory` collects every `pkg:`, `file:`, `sym:` reference in `about:` frontmatter and note bodies, checks each against `graph.Resolver.Resolve`; missing symbols/files are reported as `StaleRef{note, ref, nearest []NodeID}` (report only, R40) | `PostToolUse` hook (after code/note edits), `SessionStart` summary, `meditate` job, `doctor memory` |
| **Note graph reachability** | `memory` walks `[[wikilink]]` edges from `MEMORY.md` and reports unreachable/orphan notes or broken `[[targets]]` | `PostToolUse` auto-index hook, `doctor memory` |

## 4. Hook-automated lifecycle (zero manual upkeep required)

Every brain and memory operation runs automatically via hooks (`internal/hooks/memhook`), while keeping the exact
same verbs runnable by hand:

| Hook event | Matcher | What runs automatically | Budget / mode |
| --- | --- | --- | --- |
| `SessionStart` | `startup \| resume \| compact` | Injects `memory/MEMORY.md` pointer index + rolling `activeContext.md` summary + count of any stale code citations (if > 0); triggers overdue `meditate` check in background | sync < 50 ms (reads files only, no SQLite write) |
| `UserPromptSubmit` | all | Runs `memory.Recall` (RRF: keyword + recency + code-scope from recent touched files); injects up to 2 bodies + 3 pointers in 600 chars; skips session-seen entries | sync < 100 ms (read-only index) |
| `PreToolUse` (`Edit\|Write`) | files in repo | If editing a package with pinned `codebase/` or `feedback/` notes (resolved via `pkg:` link), injects pointer once per session (deduped via `recall-seen.json`) | sync < 30 ms (read-only) |
| `PostToolUse` (`Edit\|Write`) | `memory/**/*.md` | Re-parses changed note into `state/memory/index.db`, validates `[[wikilinks]]` and code refs, and regenerates `memory/MEMORY.md` atomically if the file set or descriptions changed | sync < 100 ms |
| `SubagentStart` | dispatch | Resolves `Owned:` paths via `codegraph` (`sync: skip`) to `pkg:`/`file:` ids; attaches up to 3 relevant note pointers (≤ 1 KB) to the brief | sync < 50 ms |
| `Stop` / `PreCompact` / `SessionEnd` | all | Captures reply tags (`DECISION:`, `BUG:`, `NEXT:`, `NOTE:`); when work floor is met, enqueues async **`reflect` / `update` job** (extracts durable learnings, routes structural fixes → todo/rule candidate, codebase gotchas → `memory/codebase/`, owner corrections → `memory/feedback/`, decisions → `decisionLog.md`, with `about:` code links verified via `codegraph`) | async background worker |
| Scheduled / `SessionStart` (> 24 h) | periodic | Enqueues async **`meditate` / `consolidate` job**: folds `access.jsonl` into `weight`/`last_access`, checks stale code citations via `codegraph`, merges exact duplicates, distils repeated notes (≥ 2 independent notes) into `principles/` or rule candidates, rotates `sessionHistory.md` to `archive/`. **Never splits a note by length.** | async background worker |

## 5. Build sequence

1. **Feature 1 (`codegraph`):** ships `core/graph.NodeID` (`pkg:`, `file:`, `sym:`) and `core/graph.Resolver`, plus
   Markdown link/path extraction (`extract/markdown.go`) so `codegraph` already sees Markdown → code references on
   day 1.
2. **Feature 6 (`memory` + unified graph):** builds `core/memo`, `memory/` store + `index.db` + `[[wikilink]]` parser
   + `MEMORY.md` generator + `Recall` (RRF + code-scope) + `CheckStale(graph.Resolver)`.
3. **Feature 9 (`hooks/memhook`):** wires all 7 hook automation rows above.

## 6. Open decisions

- [x] **D1 — Memory bank scope & SQLite split logic (settled by owner, 2026-12-04).**
  **Decision:** **Single shared `memory/` bank on disk** (all files live in one place; no per-repo folder splits).
  **SQLite (`state/memory/memory.db`) owns the split and linking logic** (`doc_scopes` for `repo`, `project`,
  `keyword`, plus `links` for `pkg:`, `file:`, `sym:`, plus path tracking) — Markdown files are not the only source.
  SQLite projects `MEMORY.md` into per-repo/project sections (`## Global`, `## claude-code`, `## <other-repo>`) and
  scopes/boosts recall by active repo, project, keyword and touched codegraph nodes.
- [ ] **D2 — `ruminate` (mining past transcripts) trigger.**
  (a) Manual CLI verb (`claude-code memory ruminate --days 14`) only, since batch transcript mining is expensive.
  (b) Weekly scheduled job. Recommended: (a) — keeps expensive batch mining opt-in while daily `reflect` and
  `meditate` stay hook-automated. Answer: —
- [ ] **D3 — Vector embeddings in `state/memory/index.db`.**
  Start with RRF over `keyword` (FTS5 BM25 title × 3, phrase-first) + `recency` + `code-scope` (zero external
  embedder latency); add optional `vector` rank (`chromem-go` or SQLite `vectors` table) only after recall eval
  measurements justify it. Recommended: yes (matches `schema-memory-hooks.md` D3). Answer: —
