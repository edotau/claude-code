---
scope: harness
when: editing memory bank code, recall, dream, or promotion
paths:
  - "internal/memory/**"
---
# Memory Bank — Session-to-Session Store (`~/.claude/memory/`)

One local-only git repo, never pushed.
`claude-code memory path` prints it; SessionStart repairs project memory symlinks to it.
Keep session state here; point to durable rules/CLAUDE.md instead of copying them.

Five typed files sit beside native topic files, generated MEMORY/catalog and append-only index.
Folders: archive, handoffs, reports, knowledge, worktrees, feedback, notes, techdebt.
Handoff/report/worktree names are dated. Techdebt is searchable/cataloged, never prompt recall.
Layout stamp: `.layout` (`flat 4`).
`memory path [handoffs|reports|knowledge|worktrees|techdebt] [NAME]` strips old key prefixes, adds missing
`.md` and dates dated-folder names; no NAME prints the root. Placement: `rules/documentation.md`.

## Precedence

`internal/memory` code → this file's contracts/caps → `internal/assets/memory/prompts/`.
Each fact has one home.

## Verbs

Use `claude-code memory -h` and `memory <verb> -h`; off-menu plumbing remains dispatchable.
Judgment verbs supply embedded procedures; update runs them for the live session or transcript.

- Read: `search <terms>`, `search --open N <terms>`, `search --id <id>`, `path`, `review [--timeline N]`,
  `feedback list [--rank]`, `feedback show <id>`.
- Write: `remember <fact> [--type]`, `feedback add|approve|close`, `init`, `update [--transcript]`,
  `update --catchup [--dry-run] [--skip ID]`, `report`, `fmt [--check|--own]`.
- Settle: `index`, `update --dream [--force|--dry-run]`; its dry-run audits without a model.
- Move: `feedback promote <id> --to <target>`; `sandbox [--empty]` gives a disposable bank with origin-only vault.
- Shadow: `shadow --rebuild`, `shadow --conflicts [--resolve | --clear <path>]`; merge and held-copy mechanics:
  `docs/reference/memory-details.md` → Shadow merge and held copies.
- Hooks start `watch` and `update --catchup`; catch-up also runs daily learning and drains queued jobs.

## Promotion ladder

Keep one copy. Each step prints the target, block and editing procedure.

1. `feedback promote --to rules`: standards or software/language rules only, never workflows/CLAUDE.md.
   `--to skill`: SKILL.md or references for procedures.
2. `feedback promote --to claude-md`: Hard rules only; requires 3+ entries and a hard prohibition,
   and runs only inside dream's own promotion judgment.

## Files + mutation contracts

| File | Content and mutation |
| --- | --- |
| `activeContext.md` | Replace each session end: focus, questions, blockers, next steps |
| `progress.md` | Replace each session end: What Works / In Progress / What's Next / Known Issues |
| `decisionLog.md` | Dated decisions/rationale; append newest first, supersede never delete |
| `conventions.md` | Append learned patterns; dream prunes |
| `sessionHistory.md` | Append newest first; rotate overflow to `archive/sessionHistory-<yyyy-mm>.md` |

Typed files have no frontmatter. Preserve note metadata, including pinned.
`memory index` files loose feedback notes under feedback and other non-core notes under notes.
Generated catalog is rewritten whole; never hand-edit generated MEMORY.md.

Index is append-only for Go: owner edits, entry bytes and unknown text are kept; identical entries dedup; nothing is
reordered or truncated. Refresh holds the bank lock and refuses symlinks, non-regular files or aliasing among index,
MEMORY, catalog and `state/harness/memory/memory-md.prev`; protocol: `internal/memory/bank_region.go`. Open handles
across a moving refresh and stale index saves can lose input; git keeps commits and a failed install keeps moved text
in the kept copy. A hand-deleted index record returns while pending MEMORY input or the kept copy still holds it;
remove it there too.

Only `metadata.pinned: true` pins. MEMORY shows pinned/newest notes (20 newest pointers), using built rows for entries
over 512 bytes, four lines or containing markers; dated handoff/report/knowledge pointers join newest.
It includes 10 newest unresolved entries plus a count. Failed refreshes set session-start advice;
`memory review` explains them. Loader overflow drops oldest pins and advises unpinning.

## Maintenance

Follow `principles.md` → Maintenance and cleanup; a merged note keeps its name, metadata and any pinned flag;
repoint links including editable index entries, delete folded files, then run `claude-code memory index` last.

## Replaced entries

Save reversals with `claude-code memory remember --supersedes <old id> '<fact>'` (`--type project` for decisions).
Legacy Supersedes id/title prose still reads; code fences and quoted examples do not count.
Settle strikes old titles and adds replacement id/date in decisions, conventions and archives, without moving blocks.
Unknown ids/cycles stay unmarked for `memory review`; partly struck titles remain live.
Recall follows replacements up to eight hops before limiting; unresolved/long chains return the original flagged
unavailable. Search still lists originals; search-by-id prints their pointers.

## Caps

Go enforces (`fileCaps`, `sessionHistoryMaxEntries`, `bankIndexMax*`, `loaderMax*`): progress 60 lines,
activeContext and conventions 80, decisionLog 200, sessionHistory 30 entries then rotation; generated MEMORY 120
lines / 12 KB (newest pointers drop before pins); loader 200 lines / 25 KB (oldest pins drop, refresh fails with
advice). Dream archives conventions/decisionLog overflow; activeContext/progress overflow is
removed from the bank per section after the two files are committed to the store (git history keeps it; recall never
sees it).

## Who writes what

Lifecycle mechanics (memory-start, memory-recall, memory update, steward handoff, memory-compact, dream schedule
and runner, memory index, embeddings): `docs/reference/memory-details.md` → Who writes what.

- Dream never edits rules; CLAUDE.md only receives a block its own `feedback promote --to claude-md` printed.
  Never edit a RULES:BEGIN/END region without human approval. Read changed top-level/feedback/notes files only.
  Feed one rtk candidate from the week's discover misses (command/first flag only; skip failed discovery).
- Dream rewrites `knowledge/feedback-candidates.md`: one jsonl block, one record per line, ≤2 prose lines.
  Review rejects unknown fields, fewer than two evidence files, missing store evidence, outside targets,
  duplicate ids and credentials. Approved/enforced records carry status/enforced_by and are skipped.
  After owner approval main runs `feedback approve <id>`, its launch, then `feedback close <id> <sha|file:line>`;
  closing is refused in memory jobs and commit shas must be on main. `techdebt/tests.md` stays the owner's; no
  test is filed there (R39).
