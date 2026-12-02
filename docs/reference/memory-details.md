---
when: inspecting memory shadow merge, session start, recall, update, compact, index or dream mechanics
---
# Memory bank details

Mechanics split out of `rules/persistent-memory.md` (which keeps the contracts, caps and dream prohibitions).

## Shadow merge and held copies

- `shadow --rebuild` exports until the files settle, then rebuilds the DB from them. When both sides changed, export
  converges against the stored merge base: logs merge by entry id; activeContext/progress keep the disk; every losing
  DB entry moves to `archive/` (a held copy only where no archive applies). Caps, sessionHistory rotation and archives
  run on the DB store and export. Copies live in `state/harness/memory/held/`, never the bank; settle folds an
  expired copy's unique entries into `archive/` before deleting it (7 days/20 per file).
  `shadow --conflicts [--resolve | --clear <path>]` lists, folds and resolves them.

## Who writes what

- **memory-start:** same focus/blockers/next steps/in-progress from any cwd, catalog pointer, MEMORY if native link
  is missing. Scaffold missing banks; queue daily dream; wake catch-up at most every 10 minutes unless newly queued.
  Catch-up saves at most three missed interactive sessions from 14 days, skipping live sessions, then drains jobs
  serially under `catchup.lock`. Historical replay saves history/decisions only.
- **memory-recall:** searches the whole store; index learns bounded access boosts from 30 days of
  same-session follow-ups.
- **memory update:** writes summaries/history, current focus/progress, decisions and patterns.
  Stop/SessionEnd run it after enough edits; first dispatch claims watch, which saves after 10 quiet minutes.
  PreCompact also updates. Live updates audit recent plans after unlock; historical replay skips this;
  audit failures do not fail update. Dispatched leaves are not saved by their own hooks.
- At the steward threshold, the same Stop worker writes `handoffs/<date>-session-<id8>.md`; run/completion markers
  prevent duplicates and validate full session identity.
  Detached updates (`CLAUDE_MEMORY_DETACHED`) wait up to 16 minutes for the lock; foreground waits 5 seconds.
  Safety refusal with no bank edits retries once, then records blocked without blocking Stop.
- **memory-compact:** writes a fact-only `handoffs/YYYY-MM-DD-compact-<id8>.md`, one per session/day, rewritten.
  Reload prefers a fresh model handoff, then the generated one.
- **memory update --dream:** catch up first; after any non-dry run (including not-due) it drops deleted-outside docs
  that are empty or whose 3+ content lines an `archive/` file holds; log every run to dream-results.jsonl and dream
  logs.
  Mac launchd schedules every six hours; doctor reports status. Receipts classify auth/budget/quota/failed;
  auth/budget wait for new edits before retry.
- Dream runs via the memory-job runner (`internal/agent/ask/memory.go`, `MemoryRunner`; see `rules/agent.md` → Memory
  jobs for hop order and receipt): baseline, audit, recent sessions, prune native notes, refresh bank,
  audit plans, cross-pollinate, report; archive overflow. Audit at most 10 open tasks in week-old plans via plan task.
  Go checks trunk sha/owned paths/cited store evidence, reopens failures and logs each verdict.
  Its prohibitions: `rules/persistent-memory.md` → Who writes what.
- **memory index:** capture model-added index entries, regenerate MEMORY/catalog, rotate history and commit the store.
  Dry-run writes nothing. Index/dream/update/review refresh the cached session-start notice;
  review adds 14 days of hook verdict/cap counts, while `--notice` omits them.
- Embeddings: `state/harness/memory/embeddings.db`, shared across workspaces by model, not profile.
  Model changes re-embed; damaged files are set aside as `.damaged` and rebuilt empty.
