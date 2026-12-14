---
scope: harness
---

# Memory Bank Reference (`memory/` + `state/memory/memory.db`)

The bank's layout, store schema, hook steps, backends and verb flags. What an agent needs to write a note is the
rule: [rules/memory-graph.md](../../rules/memory-graph.md).

One shared `memory/` directory in native Claude Code memory layout paired with a co-primary SQLite store at
`state/memory/memory.db` (`internal/bank`), linked with the codegraph (`internal/core/graph`) and kept current
automatically by `hooks/remember`.

## Layout and Format

All notes across workspaces live in one shared `memory/` bank (`internal/platform/paths.ConfigDir()/memory`):

```text
memory/
├── MEMORY.md                  # generated: ## Global rows with 1-hop `→` links, one count line per ## <repo>
├── codegraph/                 # auto-synced per-repo architecture maps (`codegraph/<repo>.md`)
├── principles/                # standing engineering principles
├── codebase/                  # package and symbol gotchas linked via pkg:, file:, sym:
├── feedback/                  # owner corrections and preferences (highest recall/index priority)
├── notes/                     # general reference, project, and architecture notes
├── techdebt/                  # non-blocking cleanup items by area
├── handoffs/                  # session and compaction handoffs
├── reports/                   # curated dated reports with native frontmatter (`type: report`)
├── archive/                   # rotated history, legacy worktrees, raw report dumps (skipped by Reindex)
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

`state/memory/memory.db` is co-primary with the Markdown files on disk; Go code declares one canonical schema
(`bank.Schema`) and `internal/store/sqlite.Reconcile` tracks applied snapshots and drift SQL under
`state/migrations/memory/index.json`:

- `docs`: tracks `path`, `name`, `description`, `type`, `pinned`, `kind` (`note`, `bank`, `record`), content `hash`,
  `size`, `mod_ns`, and `indexed_at`. `archive/`, legacy `worktrees/`, nested `reports/*/` bundles, and legacy
  `index.md`/`catalog.md` are skipped during `Reindex`. Un-frontmattered `handoffs/` and raw `reports/` get a
  fingerprint `record` row only so they add zero noise to recall; curated `reports/` carry native frontmatter
  (`type: report`), are FTS-searchable on demand, and are capped to 5 per section in `MEMORY.md`.
  Partial indexes (`docs_note_name`, `docs_note_path`, `links_stale`) keep note-graph and stale queries off records.
- `docs_fts`: FTS5 virtual table (`name, description, body`, `porter unicode61`) for BM25 lexical search.
- `links`: typed edges (`pkg`, `file`, `sym`, `note`, `run`, `plan`) with `line`, `source` (`note`, `migrated`),
  `stale`, and `reason`.
- `doc_scopes`: maps `(doc, scope_kind, scope_val)` where `scope_kind` is `repo`, `project`, `keyword`, or `category`
  and `source` is `frontmatter`, `cwd`, `codegraph`, `manual`, or `reflect`. Multi-word frontmatter `keywords` are
  tokenized into individual words so prompt tokens match them, and `feedback/` notes carry a typed `metadata.category`
  (`permissions-settings`, `code-design`, `routing-providers`, `agents-dispatch`, `worktrees-git`,
  `testing-verification`, `review-release`, `plans-memory`, `owner-workflow`, `project-specific`).

`doc_scopes` and `links` drive both the repo-sectioned index (`## Global`, `## <repo>`, ordered
`pinned` → `codegraph/<repo>.md` → `feedback/` + `principles/` → `notes/`/`techdebt/` → curated `reports/` capped at 5,
with 1-hop `→` links and a hard 200-line folded host cap) and Reciprocal Rank Fusion (`internal/bank/recall_rrf.go`,
`graph.go`) combining lexical BM25, in-process `semroute` static embeddings (`state/semroute/potion-base-8M.semt`),
active `file:`/`pkg:`/`sym:` code links, 1-hop graph neighbors, repo/project/category scope boosts, and
`feedback`/`principle` priority weighting (`1.15`). When writing new feedback via `memory remember --type feedback`,
`bank.Store.ResolveFeedbackTarget` classifies the category and checks existing feedback notes by category, code links,
`semroute` cosine, and domain token overlap so matching topics append a new section to the existing file instead of
creating duplicates; direct `Write`/`Edit` to `memory/feedback/*.md` gets an advisory R40 `PostToolUse` notice naming a
missing category or overlapping target file.

## Hook-Automated Upkeep (`hooks/remember`)

Memory upkeep is automated by `internal/hooks` (`remember` module) so nothing depends on a person or agent remembering
to invoke a command:

1. **SessionStart:** the host loads `memory/MEMORY.md` itself (every project's memory folder links to the bank), so
   the file keeps `## Global` rows within 12 KB and folds each `## <repo>` to a count; the hook sends only the session
   repo's rows (`bank.RepoIndex`) and `activeContext.md` cut at whole sections (skipped when a handoff autoloads),
   reports `RepoStaleCount`, and triggers a debounced background `/_graph/sync` to keep `memory/codegraph/<repo>.md`
   current. Sent rows and the host-loaded Global rows count as seen, so prompt recall does not repeat them.
2. **UserPromptSubmit & SubagentStart:** runs read-only RRF recall (`OpenReadOnly`) with 1-hop graph neighbor
   expansion (at most 2 active neighbors, only when at least one direct hit is relevant; `archive/` excluded),
   deduplicated per session across prompt, tool, and subagent recall. Prompt recall uses only typed text; background
   notifications add nothing. Prompt hits need two keywords (one for a single-keyword prompt) in their name,
   description or snippet, a `semroute` semantic match with a shared domain word, or a code link to the task; a repo
   scope alone is no match. A subagent prompt already carrying a recall index adds nothing. Recall injects pointers
   only, including matched `#L<start>-L<end>` section spans (`[§ <heading>]`) and `[ctx_search]` markers on oversized
   reports/feedback (`> 4 KiB`). With Open-Jev opted in, the top 3 semantically ordered hits are screened in one
   request (`relevant` and `prompt_injection`, with `rankFilteredHits` also honoring `actionable` and
   `contradicts_premise` when present) and only screened hits are offered; a timeout offers the unscreened hits.
3. **PostToolUse (`Edit|Write`):** incrementally reindexes changed `memory/**` notes into `state/memory/memory.db`,
   atomically rewrites `memory/MEMORY.md`, and spills oversized `reports/`/`feedback/` notes (`> 4 KiB`) into `ctxstore`
   for section-level `ctx_search`; edits to repo code files trigger a debounced background `/_graph/sync`.
4. **Stop / PreCompact (capture):** appends the turn's lines tagged `DECISION`, `BUG`, `NEXT` or `NOTE` to
   `state/memory/candidates.jsonl` for reflection and notifies `/_graph/sync`. A turn with no tagged line is put to
   Open-Jev when it is opted in; on `Stop` that question runs in a detached `.hookd Stop --capture` child (5 s
   limit), so the hook replies without waiting for the model and prints no notice for a row the child adds.
   `PreCompact` also writes the session's handoff to `memory/handoffs/<date>-session-<id8>.md`, and the session's
   next `SessionStart` names that file.
   Its `Recalled` section lists note and guidance pointers shown in the session (at most 20 each, newest last).
   Every handoff carries `<!-- agent: <claude|codex|copilot|gemini|opencode> -->` (the CLI that loads it) and
   `<!-- repo: <name> -->`, in a frontmatter note or a PreCompact one (`memo.HandoffHeader`). PreCompact writes the
   writing session's own agent; a hand-written handoff "for gemini" names `gemini` (`agy` and `antigravity` read as
   `gemini`). A Write or Edit under `memory/handoffs/` fills the `agent`, `session` and `repo` the writer left out or
   left as template placeholders from the writing session, so by default the next session of the same agent CLI loads
   it and the writing session never does; a value the writer set stays. A compaction handoff is that session's own
   resume point: the writing session's next `UserPromptSubmit` claims it in its own name (`retired` in the log), so
   only a session left right after a compaction hands its work on. A new session's `SessionStart`
   injects the newest unclaimed handoff addressed to its agent and repo, tells it to begin the `Next` items, inserts
   `<!-- offered: <session> <time> -->`, and emits a `systemMessage` telling the user the staged handoff will load and
   execute with their next message; other agents and handoffs without an agent or repo load nothing. A
   dispatched child loads none, and so does a start whose `source` is `resume` or `compact`. The session's first
   `UserPromptSubmit` replaces the offer with `<!-- claimed: <session> <time> -->`, after which no session loads it;
   the bank then reindexes, and a claimed handoff is a `record` (`bank.claimedHandoff`), out of `MEMORY.md` and recall.
   Until then a newer start still loads the handoff and replaces the offer with its own, so a start that never
   prompts holds nothing; a session whose offer was replaced, or whose handoff another session claimed, writes no
   claim and gets one context line naming that session. Each write is under a lock taken without waiting
   (`fsx.TryLock`) after a second read, so of several sessions starting at once one loads the handoff and the rest
   move on to the next unclaimed one. Newest is
   by modification time, the name breaking ties. The header is the comments before the handoff's own text (after any
   frontmatter); a start with no session id loads none. The handoff leads the `SessionStart` context, instruction
   and `Next` section first, so the shared 8192-byte budget cuts the memory index and active context before it.
   Attempts are logged in `state/memory/handoff-autoload.jsonl`.
   After the handoff is written, both seen stores reset so the compacted session may receive those pointers again.
5. **Periodic consolidation (`meditate`):** rotates aged handoffs (`> 14d`) and `sessionHistory.md` overflow to
   `archive/`, reindexes, checks repo-scoped stale citations against `codegraph` (preserving other repos' code flags),
   and surfaces pending `candidates.jsonl` reflection counts plus exact/semantic duplicates and `principles/` /
   structural-hook nominations (spilling long CLI audit/reflect output into `ctxstore`) without ever splitting notes.

## Working Memory & Optional Backends (`bank.WorkingMemory`, `internal/dbsqlx`)

- **Session working memory (`internal/bank/working.go`):** `bank.WorkingMemory` wraps an optional read-only `memo.Store`
  with session-scoped scratch entries (`Remember`/`Recall`/`ClearSession`), LRU root-session eviction
  (`SetMaxSessions`), and copy-on-write `ForkSession`/`CommitSession` so parallel workflow `fan_out` slices isolate
  writes until they pass (`workflow run --auto-memory --session <id>`).
- **Pluggable backends (`internal/dbsqlx`):** `dbsqlx.Open` and `dbsqlx.OpenWith` provide optional `sqlite`, `chromem`,
  `pgvector`, and `memory` backends with OpenAI/Ollama embedders, document ingestion, token-budgeted `BuildContext`,
  and bounded `GetHistory` (selected in workflow runs via `CLAUDE_MEMORY_PROVIDER`, `CLAUDE_MEMORY_CONNECTION`, and
  `CLAUDE_EMBED_*`). Backends implement `memo.SchemaInitializer` (`InitSchema`), expose handle getters (`DB()`,
  `Schema()`, `Pool()`), and honor `memo.BackendConfig.Setup` (`memo.BackendSetup` / `dbsqlx.SetupHook`) for custom
  post-open setup or overriding schema migrations.
- **Open-Jev feedback refinement (`internal/bank/feedback_jev.go`):** when loopback Open-Jev is running,
  `Store.ResolveFeedbackTarget` optionally refines inferred `FeedbackCategory` (`feedback_classify`) and top-3 target
  matching (`feedback_dedup`) in one prefix-cached `/v1/systemone` batch, failing open to deterministic Go (R40).

## Archive Offload (`memory/archive/` + `state/memory/.env`)

`claude-code memory init` (and `make install`) idempotently generates a non-secret `state/memory/.env` file (`0600`)
colocated beside `state/memory/memory.db` (never overwriting user edits). Off-disk archiving is **opt-in**: by default
`MEMORY_ARCHIVE_ENABLED=false` and `MEMORY_ARCHIVE_REMOTE` is empty, so `memory/archive/` stays local on disk until
configured.

- `MEMORY_ARCHIVE_ENABLED`: set `true` (alongside `MEMORY_ARCHIVE_REMOTE`) to opt into shared off-disk archiving. Once
  enabled, `memory init`, `make install`, and `memory archive` omit or remove an empty local `memory/archive/` folder;
  `--restore` recreates `memory/archive/` on demand.
- `MEMORY_ARCHIVE_REMOTE`: primary encrypted `rclone` target (for example `gdrive_crypt:vault/memory-archive`).
- `MEMORY_ARCHIVE_CACHE_REMOTE`: optional secondary/LAN `rclone` cache target (for example, local SFTP storage).
- `MEMORY_ARCHIVE_RCLONE_CONFIG`: optional `rclone.conf` path override.
- `MEMORY_ARCHIVE_VAULT_KEY`: optional secret name in `state/vault-v1.db` holding the `rclone.conf` encryption password;
  unlocked in memory via `RCLONE_CONFIG_PASS` for the child `rclone` process only, never stored in `.env` or logs.
- `MEMORY_ARCHIVE_MIN_AGE`: minimum file age before offload (default `14d`; `0` archives all files).
- `MEMORY_ARCHIVE_BUNDLE`: pack matched files into a single `memory-archive-<UTC>.tar.zst` (or `.tar.gz` fallback)
  bundle before upload (`true` by default), verify remote size via `rclone lsjson`, and delete local copies.

Agents and workflows can invoke the same engine via the `memory.archive` function tool (`offload`, `list`, `restore`)
backed by the `cli:rclone` default capability.

`claude-code storage [status|mount|unmount] [--remote R] [--dir D]` mounts the parent of `MEMORY_ARCHIVE_REMOTE`
(`gdrive_crypt:vault`) read-only at `~/DriveVault` through `rclone nfsmount`, so archives and cached models are one
`ls` away and nothing can be deleted through the mount. `mount` installs the `com.claude-code.storage` LaunchAgent
(it runs `storage serve`, which reads `MEMORY_ARCHIVE_VAULT_KEY` from the vault and execs rclone; log
`state/storage.log`) and it mounts again at every login; `unmount` stops it and removes its plist.

## Bank Sharing Across Machines (`bank.ShareBank`)

The bank is a git checkout. When it has an `origin` remote, the proxy daemon's debounced background job (the one
`hooks/remember` triggers at SessionStart, after edits and at Stop) also commits the bank's changes
(`settle: <host>`), runs `git pull --rebase origin main` and pushes. Runs are at least `ShareMinGap` (2 minutes) apart,
failed ones included (`state/memory/share.stamp`), under `state/memory/share.lock`; a failed rebase is aborted and
retried on a later run. Errors are logged by the daemon and never reach a hook.

- One machine holds the bare repo at `<config dir>/state/memory/bank.git`; the others use
  `ssh://<host>/<config dir>/state/memory/bank.git` over the tailnet.
- The bank's `.gitattributes` sets `*.md merge=union`, so appends from two machines keep both sides.
- `MEMORY.md`, `codegraph/` and `archive/` are per machine and untracked (`.gitignore`).
- The bank's `pre-push` hook refuses every remote whose URL does not end in `/state/memory/bank.git`.

## CLI Verbs (`claude-code memory`)

```bash
claude-code memory init [--root <dir>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory archive [--list | --restore <name>] [--dry-run] [--min-age D] [--bundle] [--keep-local] [--force] [--remote R] [--cache-remote R] [--env-file P] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]
claude-code memory recall [query...] [--repo R] [--project P] [--category C] [--path P]... [--graph] [--semantic] [--root <dir>] [--limit N] [--max-bytes N] [--include-stale] [--format text|json]
claude-code memory graph [--root <dir>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory migrate [--apply] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory index [--write] [--scopes [--apply]] [--bank <dir>] [--db <path>] [--max-rows N] [--format text|json]
claude-code memory meditate [--apply] [--promote] [--dry-run] [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory update [--root <repo>] [--cwd <dir>] [--reflect [--apply] [--from-reports]] [--dream] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory remember <text...|-> [--name N] [--type T] [--category C] [--into P] [--repo R] [--global] [--new] [--dry-run] [--description D] [--about kind:target]... [--format text|json]
claude-code memory search <query...> [--limit N] [--bank <dir>] [--db <path>] [--format text|json]
```

There is no `/memory` slash command of the harness's own (the host's built-in `/memory` is left free); agents run
these verbs, and `claude-code memory -h` is the current list.
