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
├── handoffs/                  # older session handoffs, unmigrated; new ones live under plans/<repo>/handoffs/
├── reports/                   # curated dated reports with native frontmatter (`type: report`)
├── archive/                   # rotated history, legacy worktrees, raw report dumps (skipped by Reindex)
├── eval/recall.json           # recall eval cases and floor (`memory eval`; not a note, never indexed)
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
  `index.md`/`catalog.md` are skipped during `Reindex`. Un-frontmattered `handoffs/` (and the handoffs indexed from
  `plans/<repo>/handoffs/`, below) and raw `reports/` get a fingerprint `record` row only so they add zero noise to
  recall; curated `reports/` carry native frontmatter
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
with 1-hop `→` links and a folded host cap of 12,000 bytes and 200 lines including manual text) and
recall fusion (`internal/bank/recall_rrf.go`, `graph.go`, `vectors.go`). A note's evidence is its BM25 score relative
to the best match times the share of the query's IDF weight it covers, its `semroute` cosine
(`state/semroute/potion-base-8M.semt`, memory-mapped) and active `file:`/`pkg:`/`sym:` code links. Repo, project and
category scope, recency and `feedback`/`principle` weighting (`1.15`) scale that evidence and never stand in for it;
1-hop graph neighbors rank below every note with evidence. One FTS pass gives each term's BM25, matched notes and IDF.
Note vectors are kept per process and in `state/memory/recall-vectors.bin`, keyed by the database file's size and
mtime and the note's content hash, so a prompt embeds only the query. Long or multi-topic notes are pointed at the
`##` section holding the most query weight and their coverage is capped at that section; notes over 64 KiB count by
meaning only. When writing new feedback via `memory remember --type feedback`,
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
2. **UserPromptSubmit & SubagentStart:** runs read-only recall (`OpenReadOnly`), deduplicated per session across
   prompt, tool, and subagent recall. Prompt recall uses only typed text; background notifications add nothing. A hit
   is shown when `memo.RecallHit.Relevant` passes: it cites the active code, or `Coverage/0.75 + Cosine/0.5 >= 1`
   (three quarters of the query's term weight alone, a cosine of 0.5 alone, or both in part); with no embedding table
   it needs two query words (one for a single-keyword prompt). Hits scoring under half of the best one are left out,
   and at most 2 notes that a shown hit links by name (`[[note]]`) follow, tagged `[linked]`; `archive/` is excluded and
   a repo scope alone is no match. A prompt or subagent brief already carrying a recall index adds
   nothing, and its notes count as shown, so later tool recall does not repeat them; `agents dispatch` fills that
   index through the same selection (`remember.BriefNotes`). Recall injects
   pointers only: the block names the bank once (`<memory-recall dir="...">`) and each line is a bank-relative path
   with its `#L<start>-L<end>` section span (`[§ <heading>]`), description and a `[ctx_search]` marker on notes over
   4 KiB. With Open-Jev opted in, the hook applies cached `prompt_injection` verdicts from
   `state/memory/screen.json` (per note path and hash) and offers unscreened hits; a detached
   `.hookd UserPromptSubmit --detached` child screens them in 500-rune chunks (at most 12) for the next prompt.
   When the child cannot start, the hook screens inline as before (`relevant` and `prompt_injection`).
3. **PostToolUse (`Edit|Write`):** incrementally reindexes changed `memory/**` notes into `state/memory/memory.db`,
   atomically rewrites `memory/MEMORY.md`, and spills oversized `reports/`/`feedback/` notes (`> 4 KiB`) into `ctxstore`
   for section-level `ctx_search`; edits to repo code files trigger a debounced background `/_graph/sync`.
4. **Stop / PreCompact (capture):** appends the turn's lines tagged `DECISION`, `BUG`, `NEXT` or `NOTE` to
   `state/memory/candidates.jsonl` for reflection and notifies `/_graph/sync`. A turn with no tagged line is put to
   Open-Jev when it is opted in; on `Stop` that question runs in a detached `.hookd Stop --detached` child (5 s
   limit), so the hook replies without waiting for the model and prints no notice for a row the child adds.
   `PreCompact` also writes the session's handoff to `plans/<repo>/handoffs/<date>-session-<id8>.md`, and the
   session's next `SessionStart` names that file. Its `Recalled` section lists note and guidance pointers shown in
   the session (at most 20 each, newest last). After the handoff is written, both seen stores reset so the compacted
   session may receive those pointers again. Writing, loading, lapse and completion: [Handoff lifecycle](#handoff-lifecycle).
5. **SessionEnd:** when the session loaded a handoff and then edited files or committed, writes its successor
   handoff and supersedes the loaded one ([Handoff lifecycle](#handoff-lifecycle)); otherwise it does nothing.
6. **Periodic consolidation (`meditate`):** rotates aged handoffs (`> 14d`) and `sessionHistory.md` overflow to
   `archive/`, reindexes, checks repo-scoped stale citations against `codegraph` (preserving other repos' code flags),
   and surfaces pending `candidates.jsonl` reflection counts plus exact/semantic duplicates and `principles/` /
   structural-hook nominations (spilling long CLI audit/reflect output into `ctxstore`) without ever splitting notes.

## Handoff lifecycle

A handoff is a session's resume point for the next session of one agent in one repo. It lives in the plans repo at
`<config dir>/plans/<repo>/handoffs/YYYY-MM-DD-<topic>.md` (`paths.ResolvePlans(...).Handoffs`, so a `PLANS_DIR`
override carries it); files already in `memory/handoffs/` stay there, unmigrated, and are not loaded.

**Second index root.** `Reindex` indexes `plans/<repo>/handoffs/*.md` in place, under the rel key
`plans/<repo>/handoffs/<file>.md`, next to the `memory/` root; nothing is copied into `memory/handoffs/`. A handoff
is a `record` row, so it stays out of `MEMORY.md` and recall, and a done or superseded one is marked retired.

**Header (schema 2).** HTML comments before the handoff's own text, read and rewritten by `memo.HandoffHeader`:

| Line | Meaning |
| --- | --- |
| `schema: 2` | Header version; a higher one is skipped, not guessed at. A schema-1 header reads as `for` its agent, `done` when it had `claimed:`, else `open`. |
| `session`, `repo`, `agent` | The writing session, its repo, and the agent CLI that wrote it. |
| `for: <agent> [<provider>]` | The session that may load it; an empty provider on either side matches. |
| `status: open\|done\|superseded <next>` | Where it stands; only `open` loads. |
| `continues: <file>` | The handoff the writing session loaded, which this one supersedes. |
| `load: <session> <agent> <provider\|-> <pid>:<start> <time>` | One line per loading session. |
| `offered: <session> <time>` | A start's offer, held until its first prompt. |
| `owner: <ref>` | The plan task (`<plan id>/<task id>`) the writing session worked on; see the D5 rule below. |

**Owner and the D5 rule.** A handoff written inside a plan task carries `<!-- owner: <ref> -->`, the task's
`<plan id>/<task id>` (`HandoffHeader.Owner`). When the loading session has the same owner, the handoff loads
whatever its agent or provider. When both sides have an owner and they differ, it does not load. When either side has
no owner, the `for:` match decides.

**Load is a lease on the loader's process.**

1. `SessionStart` takes the newest open handoff for its agent, provider and repo whose loads are all dead
   (`HandoffHeader.Verdict`), writes an `offered` line, and tells the user it will load with their next message. A
   dispatched child, a `resume` or `compact` start, and a session with no id load nothing.
2. The session's first `UserPromptSubmit` replaces the offer with a `load` line holding the host CLI's pid (the
   hook's parent, past any shell wrapper) and its start token. The lease is that process: it lapses when
   `proc.Alive` finds the pid gone or reused. On a shared host (agy, opencode) it also lapses after two hours with no
   prompt or stop from that session (`docs/reference/hooks.md` → Handoffs on each agent).
3. While a load's process is alive no other session loads the handoff. Each header write holds `fsx.TryLock` and
   reads again under it, so of several simultaneous starts one loads and the rest move on to the next handoff.
4. When every loader is gone the handoff is open again and the next start reloads it, told which session loaded it
   before and did not finish.
5. After two lapsed loads the handoff is paused: no start loads it, and each reports one notice naming
   `claude-code memory handoff done <name>`. Ask for a paused handoff by name to use it anyway.

**Done.** A handoff ends in one of two ways:

- **Successor:** the loader's `PreCompact` or `SessionEnd` writes a new handoff with `continues` naming the loaded
  one, and the loaded one becomes `superseded <new file>`. `SessionEnd` writes one only when the session edited files
  or committed since its load, so an idle session chains no empty handoffs.
- **By hand:** `claude-code memory handoff done <name>` sets `status: done` and reindexes. `memory handoff list`
  shows each handoff's status, `for`, `continues` and loads with liveness; `memory handoff targets` lists the valid
  agent and provider names for a `for` line.

**Rotation.** `RotateBank` (run by `meditate`) moves a done or superseded handoff older than 14 days to
`plans/<repo>/archive/handoffs/` in the same plans repo; an open or paused one never moves. Old `memory/handoffs/`
files over 14 days go to `memory/archive/handoffs/` as before. Rotation is local; the shadows below carry the result.

## Working Memory & Optional Backends (`bank.WorkingMemory`, `internal/dbsqlx`)

- **Session working memory (`internal/bank/working.go`):** `bank.WorkingMemory` wraps an optional read-only `memo.Store`
  with session-scoped scratch entries (`Remember`/`Recall`/`ClearSession`), LRU root-session eviction
  (`SetMaxSessions`), and copy-on-write `ForkSession`/`CommitSession` so parallel workflow `fan_out` slices isolate
  writes until they pass (`workflow run --auto-memory --session <id>`).
- **Pluggable backends (`internal/dbsqlx`):** `dbsqlx.Open` and `dbsqlx.OpenWith` provide optional `sqlite`,
  `chromem`, `pgvector`, and `memory` backends with OpenAI/Ollama embedders, document ingestion, token-budgeted
  `BuildContext`, and bounded `GetHistory` (selected in workflow runs via `CLAUDE_CODE_MEMORY_PROVIDER`,
  `CLAUDE_CODE_MEMORY_CONNECTION` and `CLAUDE_EMBED_*`). Backends implement `memo.SchemaInitializer` (`InitSchema`),
  expose handle getters (`DB()`, `Schema()`, `Pool()`), and honor `memo.BackendConfig.Setup` (`memo.BackendSetup` /
  `dbsqlx.SetupHook`) for custom post-open setup or overriding schema migrations.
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

### Shadows of the memory bank and the plans repo

With off-disk archiving enabled, the same remotes also hold one-way shadows of the two local repos, `memory/` and
`plans/`: `bank.ShadowRepos` runs `git bundle create <state dir>/shadows/<name>.bundle --all`, `git bundle verify`,
then `rclone copyto` to `shadows/<name>.bundle` under `MEMORY_ARCHIVE_REMOTE`, then `MEMORY_ARCHIVE_CACHE_REMOTE`
(every bundle reaches the first before any goes to the second), and checks the remote size with `rclone lsjson`.
`<name>` is `<host>-<folder>-<path hash>`, so two machines with a repo at the same path keep separate bundles.

- Runs are at least `ShadowMinGap` (6 hours) apart (`state/memory/shadow.stamp`) under `state/memory/shadow.lock`;
  with archiving off, the round reports `off-disk archive not enabled` and does nothing.
- Shadows are never pulled, fetched or merged back: a lost machine is restored by cloning a bundle by hand. A
  failure is returned per repo and logged by the daemon, with no retry loop.

## Bank Sharing Across Machines (`bank.ShareBank`)

The bank is a git checkout. When it has an `origin` remote, the proxy daemon's debounced background job (the one
`hooks/remember` triggers at SessionStart, after edits and at Stop) also commits the bank's changes
(`settle: <host>`), fetches origin's `main` into its own `refs/claude-code/share` (an editor's fetch at the same moment
cannot race it), rebases onto that and pushes. Runs are at least `ShareMinGap` (2 minutes) apart,
failed ones included (`state/memory/share.stamp`), under `state/memory/share.lock`; a failed rebase is aborted and
retried on a later run. Errors are logged by the daemon and never reach a hook.

- One machine holds the bare repo at `<config dir>/state/memory/bank.git`; the others use
  `ssh://<host>/<config dir>/state/memory/bank.git` over the tailnet.
- The bank's `.gitattributes` sets `*.md merge=union`, so appends from two machines keep both sides.
- `MEMORY.md`, `codegraph/` and `archive/` are per machine and untracked (`.gitignore`).
- The plans repo is not shared: `<config dir>/plans/` is its own local git repo
  (`make install` creates it; `.gitignore` excludes it from the config checkout). The same daemon job runs
  `bank.SettleRepo` on it (`settle: <host>`, no pull and no push, whatever its remotes), then shadows it and the
  bank as bundles ([Shadows](#shadows-of-the-memory-bank-and-the-plans-repo)). A checkout with no `origin` settles and
  skips the pull and push.
- The bank's `pre-push` hook refuses every remote whose URL does not end in `/state/memory/bank.git`.

## CLI Verbs (`claude-code memory`)

```bash
claude-code memory init [--root <dir>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory archive [--list | --restore <name>] [--dry-run] [--min-age D] [--bundle] [--keep-local] [--force] [--remote R] [--cache-remote R] [--env-file P] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]
claude-code memory recall [query...] [--repo R] [--project P] [--category C] [--path P]... [--graph] [--semantic] [--root <dir>] [--limit N] [--max-bytes N] [--include-stale] [--format text|json]
claude-code memory eval [--file F] [--root <dir>] [--exit-code] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory graph [--root <dir>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory migrate [--apply] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory index [--write] [--scopes [--apply]] [--bank <dir>] [--db <path>] [--max-rows N] [--format text|json]
claude-code memory meditate [--apply] [--promote] [--dry-run] [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory update [--root <repo>] [--reflect [--apply] [--from-reports]] [--dream] [--bank <dir>] [--db <path>] [--format text|json]
claude-code memory remember <text...|-> [--name N] [--type T] [--category C] [--into P] [--repo R] [--global] [--new] [--dry-run] [--description D] [--about kind:target]... [--format text|json]
claude-code memory handoff list [--repo R] [--all] [--format text|json]
claude-code memory handoff done <name> [--repo R] [--bank <dir>] [--db <path>]
claude-code memory handoff targets
```

`memory eval` scores prompt recall against the bank's own cases (`memory/eval/recall.json`, `memo.RecallCases`
schema 1): each case is a prompt and the notes any of which should come first, or no notes when nothing should be
recalled. Every case runs as a new session's prompt through the hook's own selection (`remember.EvalRecall`), with no
Jev screen and nothing recorded. The report (`memo.RecallEval`) counts wanted notes placed first and in the top 5, the
mean reciprocal rank, quiet cases, injected bytes and lines and the median time, then lists each miss. A count under
the file's `floor` is reported as `regressed`; the verb exits 0 unless `--exit-code` is passed.

```json
{"schema": 1, "floor": {"first": 29, "top5": 32, "quiet": 4},
 "cases": [{"prompt": "which tailnet node is the home gateway", "want": ["notes/sparkys-house-is-home-gateway.md"]},
           {"prompt": "zebra quokka marmot okapi"}]}
```

There is no `/memory` slash command of the harness's own (the host's built-in `/memory` is left free); agents run
these verbs, and `claude-code memory -h` is the current list.
