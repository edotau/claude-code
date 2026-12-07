---
scope: harness
paths:
  - "internal/bank/**"
  - "internal/dbsqlx/**"
  - "internal/core/memo/**"
  - "internal/cli/memory.go"
  - "memory/**"
---

# Persistent Memory Bank (`memory/` + `state/memory/memory.db`)

One shared `memory/` directory in native Claude Code memory layout paired with a co-primary SQLite store at
`state/memory/memory.db` (`internal/bank`), linked with the codegraph (`internal/core/graph`) and kept current
automatically by `hooks/remember`.

## Layout and Format

All notes across workspaces live in one shared `memory/` bank (`internal/platform/paths.ConfigDir()/memory`):

```text
memory/
├── MEMORY.md                  # generated pointer index grouped by ## Global and ## <repo>
├── principles/                # standing engineering principles
├── codebase/                  # package and symbol gotchas linked via pkg:, file:, sym:
├── feedback/                  # owner corrections and preferences
├── notes/                     # general reference and architecture notes
├── techdebt/                  # non-blocking cleanup items by area
├── handoffs/                  # session and compaction handoffs
├── reports/                   # dated review, research, and audit reports
├── archive/                   # rotated history records
├── activeContext.md           # rolling session focus, open questions, next steps
├── progress.md                # rolling feature status
├── decisionLog.md             # dated decisions
├── conventions.md             # learned repository conventions
└── sessionHistory.md          # recent session summaries
```

### Note frontmatter and `[[wikilinks]]`

Every topic note in `memory/{principles,codebase,feedback,notes,techdebt}/` carries YAML frontmatter read natively by
Claude Code and indexed by `internal/bank`:

```markdown
---
name: codegraph-layer-isolation
description: Sibling packages at rank 6 communicate via core/graph interfaces, never sideways imports
metadata:
  schema: 1
  type: codebase
  id: 3f9a1c04
  pinned: false
  repo: claude-code
  about:
    - pkg:internal/tools/codegraph
    - pkg:internal/bank
    - sym:internal/core/graph.Resolver
---

# Codegraph and memory layer isolation

- Both `internal/tools/codegraph` and `internal/bank` sit at rank 6 (`tools`) with `within = "isolated"`.
- Compose them at rank 10/11 (`hooks`, `ops`, `cli`) through `core/graph.Resolver` and `core/memo.Store`.
- Related notes: [[layer-rules]] and [[memory-schema]].
```

- **No splitting by length (owner ruling, 2026-12-04):** one topic per file and bullets over prose stand, but notes are
  never split because of line count or length. No hook, job, skill, or check splits a note or asks for it to be split.
- **Links:** notes use `[[note-name]]` wikilinks, standard Markdown links, and `pkg:<dir>`, `file:<path>`, and
  `sym:<pkg>.<Name>` code references (byte-equal to `internal/core/graph.NodeID`).

## Co-Primary SQLite Store (`state/memory/memory.db`)

`state/memory/memory.db` (`PRAGMA user_version = 1`) is co-primary with the Markdown files on disk:

- `docs`: tracks `path`, `name`, `description`, `type`, `pinned`, `kind` (`note`, `bank`, `record`), content `hash`,
  `size`, `mod_ns`, and `indexed_at`. `record` files (`reports/`, `archive/`, `handoffs/`) get a fingerprint row only so
  they add zero noise to prompt recall.
- `docs_fts`: FTS5 virtual table (`name, description, body`, `porter unicode61`) for BM25 lexical search.
- `links`: typed edges (`pkg`, `file`, `sym`, `note`, `run`, `plan`) with `line`, `stale`, and `reason`.
- `doc_scopes`: maps `(doc, scope_kind, scope_val)` where `scope_kind` is `repo`, `project`, or `keyword` and `source`
  is `frontmatter`, `cwd`, `codegraph`, `manual`, or `reflect`.

`doc_scopes` drives both the repo-sectioned `memory/MEMORY.md` index (`## Global`, `## claude-code`, `## <repo>`) and
Reciprocal Rank Fusion (`internal/bank/recall_rrf.go`) combining lexical BM25, active `file:`/`pkg:`/`sym:` code links,
and repo/project scope boosts.

## Hook-Automated Upkeep (`hooks/remember`)

Memory upkeep is automated by `internal/hooks` (`remember` module) so nothing depends on a person or agent remembering
to invoke a command:

1. **SessionStart:** loads `memory/MEMORY.md` and `activeContext.md`, and reports stale citation counts.
   Injected index pointers count as seen for the session, so prompt recall does not repeat them.
2. **UserPromptSubmit & SubagentStart:** runs read-only RRF recall (`OpenReadOnly`), deduplicated per session
   across prompt, tool and subagent recall. Prompt recall uses only typed text; background notifications add nothing.
   Prompt hits need two keywords (one for a single-keyword prompt) in their name, description or snippet, or a code
   link to the task; a repo scope alone is no match. A subagent prompt already carrying a recall index adds
   nothing. Recall injects pointers only.
3. **PostToolUse (`Edit|Write` on `memory/**`):** incrementally reindexes changed notes into `state/memory/memory.db`
   and atomically rewrites `memory/MEMORY.md`.
4. **Stop / PreCompact (capture):** appends the turn's lines tagged `DECISION`, `BUG`, `NEXT` or `NOTE` to
   `state/memory/candidates.jsonl` for reflection. `PreCompact` also writes the session's handoff to
   `memory/handoffs/<date>-session-<id8>.md`, and the session's next `SessionStart` names that file.
   Its `Recalled` section lists note and guidance pointers shown in the session (at most 20 each, newest last).
   After the handoff is written, both seen stores reset so the compacted session may receive those pointers again.
5. **Periodic consolidation (`meditate`):** checks stale citations against `codegraph`, merges exact duplicates, and
   rotates `sessionHistory.md` overflow to `archive/` without ever splitting notes by length.

## Working Memory & Optional Backends (`bank.WorkingMemory`, `internal/dbsqlx`)

- **Session working memory (`internal/bank/working.go`):** `bank.WorkingMemory` wraps an optional read-only `memo.Store`
  with session-scoped scratch entries (`Remember`/`Recall`/`ClearSession`), LRU root-session eviction
  (`SetMaxSessions`), and copy-on-write `ForkSession`/`CommitSession` so parallel workflow `fan_out` slices isolate
  writes until they pass (`workflow run --auto-memory --session <id>`).
- **Pluggable backends (`internal/dbsqlx`):** `dbsqlx.Open` provides optional `sqlite`, `chromem`, `pgvector`, and
  `memory` backends with OpenAI/Ollama embedders, document ingestion, token-budgeted `BuildContext`, and bounded
  `GetHistory` (selected in workflow runs via `CLAUDE_MEMORY_PROVIDER`, `CLAUDE_MEMORY_CONNECTION`, and
  `CLAUDE_EMBED_*`).

## CLI Verbs (`claude-code memory`)

```bash
claude-code memory reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]
claude-code memory recall [query...] [--repo R] [--project P] [--path P]... [--limit N] [--max-bytes N] [--include-stale] [--format text|json]
claude-code memory stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory index [--write] [--scopes [--apply]] [--bank <dir>] [--db <path>] [--max-rows N] [--format text|json]
claude-code memory meditate [--dry-run] [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory update [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory remember <text...|-> [--name N] [--type T] [--description D] [--about kind:target]... [--format text|json]
claude-code memory search <query...> [--limit N] [--bank <dir>] [--db <path>] [--format text|json]
```

There is no `/memory` slash command of the harness's own (the host's built-in `/memory` is left free); agents run
these verbs, and `claude-code memory -h` is the current list.
