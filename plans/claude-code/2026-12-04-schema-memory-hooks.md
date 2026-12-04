# Plan: Schema catalog for memory and hooks (types, carriers, DAG)

Suggested slug: schema-memory-hooks

Date: 2026-12-04. Snapshot: `c2aa14027` (line numbers are as of that commit and drift; function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Intended file name: `plans/claude-code/2026-12-04-schema-memory-hooks.md`. Plan mode allowed writes to this path only;
moving it is the main session's step.

## Context

**Goal.** Owner, 2026-12-04: "there's also the database memory, how do we want that set up, hooks, so settle down and
consider every part of the code base mapped out"; "I want to know every schema and type value to be defined and that I
can follow through a DAG"; "what Markdown or YAML you would consider and why"; "one schema all the way through"; the key
is "reusability", not naming. On record: the directory structure is itself memory; the harness is as deterministic as
possible. Rulings: R40 (no new deny, gate, wait or lock), R36 (two overlay schemas), R41 (no new test without a yes),
change-protocol item 5 (every disk format registered in `internal/platform/schemas`).

**This file is a design catalog.** It changes no code. Parent plan:
`2026-12-04-inventory-as-found.md` (Appendix A1, A2 are this
area; A3 access and A4 orchestration are neighbours).

**Out of scope.** Access types (A3), orchestration types (A4: run, order, stage, dispatch, plan task, lane). This
catalog imports their ids as opaque typed strings and names the one status vocabulary it shares with them (`JobStatus`,
section 1.2).

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| `state/memory.db` is at `user_version` 9 with 9 migration steps | Holds | `internal/memory/shadow/shadow.go:27-30` (`memorySteps`), `SchemaVersion()` `:138` |
| `docs.grammar` holds only `dated`, `bullets`, `sections` (A1) | **Wrong** | whole-file docs store `note`, `record` or `file` as grammar, and their one entry has `kind` `file`: `shadow.go:689-700` |
| Every entry already has a stable stored identity | Holds | `entries.uid` = 32 hex, unique, minted by trigger `entries_uid_ai`, kept across re-import by `shadowIdentity` (`shadow/envelope.go:28-38`, `shadow.go:455-547`) |
| Stored 8-hex id exists only in three files | Holds | `idFiles` `internal/memory/doc.go:672`; `ref` grammar `[z]<8 hex>[-<slug>]` `doc.go:58` |
| An integer revision exists per entry | Holds | `entries.version`, bumped by `priorEntry.reimported` `shadow.go:539-547` |
| The `vectors` table is diagnostic-only (A1) | **Wrong** | it is never read or written: the only statements are two `DELETE`s (`shadow.go:212`, `:370`). Live vectors are in `embed_rows`/`embed_meta`/`embed_claim` (`shadow/vectors.go:22-27`) |
| Prompt recall is keyword-only (A1) | Holds | `PromptRecall` and `AgentRecall` both call `recallPicks(..., false, false)` (`recall.go:276`, `:457`); the cosine blend (`recall.go:483-505`, 150 ms budget `embed.go:43`) runs only for the explain/eval callers |
| Hook surfaces are `native`, `hosted`, `plugin` (A2) | Partly | a fourth exists: every Claude launch's `--settings` layer carries `launchGroups = {"web", "safety-claude-edit"}` (`settings/launch.go:56-57`), so `AgentOnly` means "not in settings.json" |
| A2 lists every group | **Wrong** | `safety-edit` and `safety-claude-edit` are missing from it (`hookspec.go:131-137`) |
| Every verdict word is produced | **Wrong** | `held` is declared and never set; `refused` is an allow that rewrites the hand-back (`dispatchhook/leaves_receipt.go:67`), `passed` an allow with a note (`:399`) |
| Timestamps are UTC | **Wrong** | telemetry `t` and the update receipt format local time (`hooktelemetry/write.go:169`, `update.go:144`); tag events and the access log use UTC |
| `entries.deleted = 1` has one meaning | **Wrong** | set both when an op removes an entry (`shadow/store.go:300`) and when an outside edit removed it (`shadow/export.go:535`) |
| `entries_fts` is used | Holds | one `MATCH` query, `shadow/recall.go:132`; ranked search runs on the custom `recall.idx` segments (`bank_segment.go`, `recall_log.go:683`) |
| `memory.db` is registered in `platform/schemas` | **Wrong** | only `memory-embeddings` (legacy `embeddings.db`, `embed_store.go:340`) and `memory-catchup-heads` (`catchup.go:58`) are |
| The claims ledger is unregistered (A4) | **Wrong** | `claims` is registered, schema 1: `internal/hooks/wthook/claims.go:35` |
| Hook input is one struct plus an untyped map | Holds | `core.Input` and `doc map[string]any`, `internal/hooks/core/input.go:31-50`; 36 distinct `Nested(...)` key paths and 30 map-index keys counted by `git grep` at the snapshot |
| The hook decision has three values and six verdict words | Holds | `Decision` `core/output.go:175-181`; `Verdict*` `:184-191`; telemetry outcomes `hooktelemetry/write.go:23-31` |
| Note frontmatter is nested under `metadata:` | Holds | key counts over the store (keys only): `feedback/` 69 files all with `name`, `description`, `metadata.type`; `notes/` 80 of 82. Also present and unlisted in A1: `metadata.originSessionId` (19 + 41 files) |
| Session state is spread over per-session text files | Holds | `state/harness/memory/` name counts: 5710 `root-<sid>`, 4337 `tags-<sid>*`, 321 `stamp-`, 288 `count-`, 110 `watch-`, plus `handoff-`, `handoff-run-`, `update-result-` |

**Approaches.**

- DECISION: keep sqlite `state/memory.db` as the one source of truth and extend it by one migration step (v10): typed
  `CHECK` enums, one entry id (`EntryID`: today's 8-hex marker id, given to every entry and unique store-wide), a
  `links` table that carries every relation (supersedes, code, orchestration), `vectors` re-keyed by `EntryID`.
  Markdown stays an export. Safe to stop after the migration: exports are byte-equal because `lines`, `header`,
  `hidden`, `frontmatter` and every existing marker value are untouched.
- DECISION: nothing on a hook's hot path opens sqlite that does not open it today. Per-session state, the access log
  and the seen set stay files (typed JSON and JSONL); the db is written by `Remember` and `Consolidate` only.
- DECISION: one typed hook input per event, decoded leniently beside the existing `core.Input` (unknown keys kept in
  `Extra`, a wrong-typed key reads as zero exactly as `Nested` does today), so no payload that passes today is refused
  tomorrow (R40).
- DECISION: two status vocabularies replace the six in A2, because they describe two kinds of thing: `Decision` (what a
  hook tells the vendor: `allow`, `ask`, `block`) and `JobStatus` (where background work stands, shared with
  orchestration stage status). What else a module did (`Effect`) is derived from the result's fields, and its execution
  health (`Health`) is a separate field, since a panicked module has no decision.
- Rejected: a second database for vectors, jobs or session state. One more store means one more migration list and
  one more export guard; the embedding tables already live in `memory.db`.
- Rejected: making Markdown the source of truth again. Outside edits are already imported before each write
  (`BankStore.Apply`); the db gives `CHECK`ed enums and joins that Markdown cannot.
- Rejected: wikilinks (`[[id]]`). No parser exists, markdownlint/mdsmith and VS Code do not follow them, and existing
  pointers are Markdown links that the index already repoints on a move.
- Rejected: replacing `core.Input` in one change. About 20 handler files read the map; the typed structs are added
  first and handlers move one group at a time.

Shared conventions used below: every id is a named type; RFC3339 UTC timestamps; every persisted file carries integer
`schema`; JSON for machine state, JSONL for append-only logs, sqlite for queried stores, Markdown with YAML frontmatter
for human-authored documents. One convention is argued with, in 1.1: a child id embeds its parent only when the parent
can never change.

---

## 1. Type catalog

Notation: **R** required, **O** optional. "Replaces" names the type or spelling in today's code.

### 1.1 Ids

| Type (Go) | Format | Example | Parent reference | Replaces |
| --- | --- | --- | --- | --- |
| `memory.DocID` (`string`) | store-relative slash path ending `.md` | `feedback/feedback-testing.md` | the directory is the parent (folder = `DocKind` + role) | `docs.path`; `Doc.Name` |
| `memory.EntryID` (`string`) | 8 lowercase hex, unique store-wide, minted for every entry of every doc | `3f9a1c04` | field `Entry.Doc DocID` | stored `<!-- id:xxxxxxxx -->` (same values kept), derived `z` + 8 hex ref, `<hex>-<slug>` alias, 16-hex block sums in `recall-seen` |
| `memory.EntryUID` (`string`) | 32 lowercase hex, internal; never shown to a model or written to Markdown | `9c2e…` (32) | — | `entries.uid` (unchanged): keeps row identity when a hand edit strips a marker |
| `memory.Rev` (`int`) | positive integer, +1 per content change | `3` | belongs to its `EntryID` | `Op.Read` content ref (`z…`), `bank_store.Version` |
| `memory.TagID` (`string`) | `<SessionID>:t<seq>` | `805154aa-4c5c-4edb-b904-171e5cd35cfa:t17` | embeds the session (immutable) | none (tags have no id today) |
| `memory.JobID` (`string`) | `job-<yyyymmddThhmmss.mmm>-<kind>` | `job-20261204T074943.626-update` | field `Job.Session` | queue file name `<kind>-<key32>-<sha256>.json`; log name `update-20261204-024701.804.log` |
| `memory.BatchID` (`string`) | `<JobID>/b<attempt>` | `job-20261204T074943.626-update/b1` | embeds the job | none |
| `memory.OpRef` (`string`) | `<BatchID>#<index>` | `job-20261204T074943.626-update/b1#0` | embeds the batch | op index in error text `op %d` |
| `memory.RecallID` (`string`) | `rc-<yyyymmddThhmmss.mmm>-<p\|d\|s>` | `rc-20261204T080102.114-p` | field `Session`, and `ToolUse` for dispatch recall | none |
| `memory.HandoffID` (`string`) | file stem `<yyyy-mm-dd>-<session\|compact\|topic>-<id8 or slug>` | `2026-12-04-session-805154aa` | field `Session` | `stewardHandoffPath`, `generatedHandoff` names |
| `memory.CandidateID` (`string`) | `fc-<slug>` (unchanged) | `fc-rtk-find-flag` | — | `candidateIDRE` |
| `hook.RunID` (`string`) | `hk-<yyyymmddThhmmss.mmm>-<Event>` | `hk-20261204T080102.114-PreToolUse` | field `Session` | none (telemetry rows of one process are not joined today) |
| `hook.ModuleName` (`string`) | registry name, `[a-z]+(-[a-z]+)+` | `safety-scan` | field `Group` | `EventSpec.Name` |
| `hook.ToolUseID` (`string`) | vendor opaque | `toolu_01AbCdEf` | field `Session` | `in.Nested("tool_use_id")` |
| `hook.AgentID` (`string`) | vendor opaque subagent id | `a1b2c3d4e5f6a7b8` | field `Session` | `Input.AgentID`, `SubagentID()` |
| `session.ID` (`string`) | vendor opaque, `[A-Za-z0-9_-]{1,64}` | `805154aa-4c5c-4edb-b904-171e5cd35cfa` | — (root) | `Input.SessionID`; `looksLikeSessionID` |
| `worktree.FailureID` | unchanged: 12 hex = sha256(kind NUL subject) cut to 12 (`failures.go:182`), the dedup key | `4be19c07a2d3` | — | untyped `string` |
| `worktree.AskID` | unchanged: 4 hex of a text hash (`asks.go:58`) | `9f3c` | field `Session` | untyped `string` |
| Imported, owned by A4 | `RunID`, `OrderID`, `StageID`, `DispatchID` (`20261204T070116.130-gemini`), `TaskID` | — | — | stored here only inside `LinkRef` |

Conflict with "a child id references its parent": an entry moves between docs when sessionHistory rotates into
`archive/` and keeps its identity (`claimMoved`, `shadow.go:549-568`). An id that embedded the doc would change on
rotation and break every link to it. So `EntryID` references its parent through the `doc` column, and only ids whose
parent is immutable (`TagID`, `BatchID`, `OpRef`) embed it.

Why 8 hex and not a wider id: every existing marker, plan citation and transcript mention keeps its value, so the
migration rewrites no Markdown byte. A collision is a mint-time event, not a correctness problem: the `UNIQUE` index
refuses the insert and `mint` already retries with the next salt (`ops.go:402-415`). The first draft of this catalog
proposed `e` + 12 hex; that would have rewritten every marker and broken the byte-equal export check (D1).

`memory.LinkRef` (`string`), the one typed pointer used in frontmatter, ops and the `links` table: `<kind>:<value>`.

| Kind | Value | Example |
| --- | --- | --- |
| `entry` | `EntryID` | `entry:3f9a1c04` |
| `doc` | `DocID` | `doc:knowledge/direct-or-lane-times.md` |
| `tag` | `TagID` | `tag:805154aa-…:t17` |
| `session` | `session.ID` | `session:805154aa-4c5c-4edb-b904-171e5cd35cfa` |
| `run`, `order`, `stage`, `dispatch` | A4 ids, opaque here | `dispatch:20261204T070116.130-gemini` |
| `plan` | `<repo>/<file stem>` | `plan:claude-code/2026-12-04-schema-memory-hooks` |
| `task` | `<plan>#<task id>` | `task:claude-code/2026-12-04-schema-memory-hooks#1.2` |
| `pkg` | Go import path relative to the module, or a repo directory | `pkg:internal/memory` |
| `file` | repo-relative path | `file:internal/memory/ops.go` |
| `sym` | `<pkg>.<Symbol>` | `sym:internal/memory.Op` |
| `commit` | 7–40 hex | `commit:c2aa14027` |
| `rule` | repo-relative rule or skill path | `rule:rules/hooks.md` |

### 1.2 Enums (every allowed value)

| Enum (Go) | Values and meaning | Replaces |
| --- | --- | --- |
| `memory.DocKind` | `bank` one of the five typed files · `archive` rotated bank text · `note` a person's or model's standing note (feedback, notes, knowledge, techdebt) · `record` a dated artifact (reports, handoffs, worktrees) | `docs.kind` (same four) |
| `memory.Grammar` | `dated` a level-2 heading starts an entry · `bullets` a column-0 bullet or level-2 heading starts one · `sections` heading with bullets under it · `whole` the file is one entry | `dated`, `bullets`, `sections`, and the three whole-file spellings `note`, `record`, `file` |
| `memory.EntryKind` | `heading` · `bullet` · `whole` | `heading`, `bullet`, `file` |
| `memory.EntryType` | `decision` a choice and its reason · `convention` a learned pattern · `progress` state of work · `session` one session's summary · `context` current focus · `feedback` an owner correction or preference · `reference` a pointer or fact about the environment · `knowledge` promoted, stable · `techdebt` a filed defect · `report` · `handoff` · `worktree` (lane ledger) | search-view `decision`, `convention`, `progress`, `session`, `context`, `topic`, `knowledge`; note `metadata.type` `feedback`, `project`, `reference`, `user` (`project` → `decision`, `user` → `convention`, `topic` → `reference`) |
| `memory.FeedbackClass` | `correction` · `preference` · `process` · `tooling` (unchanged meanings, `bank_remember.go:34`) | `metadata.class` |
| `memory.EntryState` | `live` · `superseded` replaced by another entry (a `supersedes` link points at it) · `closed` done or stale, kept, not exported or recalled · `archived` moved to an archive doc · `deleted` removed by an outside edit of the Markdown, kept for the conflict record | `entries.deleted` 0/1, struck-title parsing (`isSupersededBlock`), `memoryEntry.archived`/`superseded`, `SearchHit.replaced` 0/1/2 |
| `memory.SearchBank` | `home` the store's bank files · `archive` · `native` Claude's native memory directory (outside the store) · `knowledge` · `techdebt` (searchable, never prompt recall) | `SearchHit.Bank` strings |
| `memory.LinkRel` | `supersedes` src replaces dst entry · `about` src concerns a code or plan object · `from` provenance: who or what wrote src · `cites` src mentions dst · `promoted-to` src was copied into a rule or skill | `Supersedes <id>.` / `Replaced by <id> (<date>).` prose, `deriveArea`, `HandoffFile` |
| `memory.OpName` | `add` · `update` · `supersede` · `close` · `noop` · `archive` (Go-built batches only) | `opNames` + `opArchive` (unchanged) |
| `memory.CloseReason` | `done` · `stale` · `superseded-by` | `closeReasons` (unchanged) |
| `memory.Target` | `activeContext` · `progress` · `decisionLog` · `conventions` · `sessionHistory` · `feedback` · `note` · `techdebt` | `targets` (unchanged) |
| `memory.Section` | activeContext: `Current Focus`, `Open Questions`, `Blockers`, `Next Steps`, `Parked` · progress: `What Works`, `In Progress`, `What's Next`, `Known Issues` | `sectionsOf` (unchanged) |
| `memory.OpOutcome` | `applied` the store changed · `unchanged` duplicate or no-op · `rejected` validation failed, nothing written · `conflict` the entry moved past the revision the writer read | `OpResult.Outcome` reusing `DreamOK`/`DreamNoop`/`DreamFailed` (`ok`, `noop`, `failed`) and the reason text `changed since read` |
| `memory.OpReason` | `duplicate` · `already-archived` · `dropped-cap` session state past its cap · `unknown-entry` · `ambiguous-entry` · `stale-read` · `invalid` (the message goes in `Detail`) | free `OpResult.Reason` strings (`ops.go:85-90`, `:193`, `:209`, `:390-397`) |
| `memory.HandoffKind` | `session` steward- or model-written for a session · `compact` generated by PreCompact · `topic` hand-written | file-name patterns `-session-`, `-compact-` |
| `memory.GateOutcome` | `dispatched` a worker was spawned · `skipped` no new work · `noted` Stop returns the existing not-saved note · `failed-open` the gate errored, nothing saved | `gateResult{Blocked, FailedOpen}`; stamp field 2 (`bg`, `catchup`, a count) |
| `memory.TagKind` | `decision` · `bug` · `next` · `note` | `tagKinds` `DECISION:`, `BUG:`, `NEXT:`, `NOTE:` |
| `memory.JobKind` | `update` session-end save · `dream` consolidation · `embed` vector mint · `index` generated-file refresh | `queueKinds` (`update`, `dream`); embed and index run unqueued today |
| `memory.JobTrigger` | `stop` · `pre-compact` · `session-end` · `session-start` · `schedule` · `manual` · `catchup` | `Trigger*` (`update_gate.go:36-40`), `DreamTrigger*` (`verbs.go:432-436`), stamp state `catchup` |
| `status.JobStatus` (shared with A4 stage status) | `pending` queued or dispatched, not started · `active` a worker holds it · `completed` finished; see `JobOutcome` · `failed` finished with an error; see `FailClass` · `stopped` cancelled or superseded by a newer job with the same key | update `pending`/`ok`/`failed`/`blocked`; dream `ok`/`noop`/`failed`; failure job `queued`/`running`/`done`/`failed` (and the comment's `landed`) |
| `memory.JobOutcome` (only when `completed`) | `changed` bank files changed · `unchanged` nothing to write · `fallback` the tools-on run did the work, the typed batch did not apply | dream `noop`, update `bank_updated=true/false`, `typed=ok/fallback` |
| `memory.FailClass` (only when `failed`) | `auth` · `budget` · `quota` · `failed` | `JobClass*` (`update.go:1080-1085`), unchanged |
| `memory.RecallKind` | `prompt` per-prompt injection · `dispatch` block appended to a spawn brief · `search` CLI · `explain` CLI with trace | access reasons `prompt-recall inject`, `memory search`, `memory show` |
| `memory.RecallMode` | `body` entry injected whole · `pointer` one line with id | seen-set prefix `p:` vs bare key |
| `memory.RankSource` | `keyword` · `vector` · `recency` | — |
| `memory.CandidateStatus` | `proposed` · `approved` · `enforced` | `""`, `approved`, `enforced` (`candidates.go:25-30`) |
| `memory.ConflictKind` | `deleted-outside` · `both-changed` · `changed-during-export` | same three, plus `envelope` (peer sync, removed in v8: see D6) |
| `status.OpenState` | `open` · `closed` | `conflicts.resolved` 0/1, ask `open`/`done` |
| `hook.Event` | `PreToolUse` · `PostToolUse` · `PostToolUseFailure` · `SubagentStart` · `SubagentStop` · `SessionStart` · `UserPromptSubmit` · `Stop` · `SessionEnd` · `PreCompact` · `WorktreeCreate` · `WorktreeRemove` | `settings.Event*` string constants |
| `hook.Agent` | `claude` · `codex` · `copilot` · `gemini` · `opencode` · `pi` | `agentid.*` (unchanged) |
| `hook.Surface` | `native` the vendor's own hook file · `launch` Claude's per-launch `--settings` layer · `hosted` the headless host runs it around a run · `plugin` an in-process plugin calls it | `SpecsFor` surface strings, `Group.AgentOnly` + `launchGroups` |
| `hook.Decision` | `allow` proceed · `ask` the vendor asks the user (Claude only; elsewhere rendered as a refusal) · `block` do not proceed (on `Stop`/`SubagentStop`: keep the turn going) | `Decision` `Allow`/`Ask`/`Block`; verdict `block`, `ask`; telemetry `deny`, `block` |
| `hook.Effect` (derived from the result's fields, never stored on it) | `context` model-visible text · `message` user-visible note · `rewrite-input` · `rewrite-output` · `raw` raw stdout and exit code (worktree group) | verdict `rewrite`; `refused` (= `allow` + `rewrite-input`, rule `relay-not-run`); `passed` (= `allow` + `message`, rule `receipt`); `held` (never set) goes away |
| `hook.Boundary` | `recall` · `update` · `session-start` · `compact` · `tags` · `slot` · `plan-claim` · `path-claim` · `lane-queue` · `failures` · `msgs` | none: which module calls what is only in handler code |
| `hook.Health` | `ok` · `overrun` past its budget · `panic` · `dropped` the day file was full | telemetry `overrun`, `panic`, `dropped` |
| `hook.Process` | `shared` runs inside the per-event dispatcher · `own` its own process (today `Gate: true`) | `Group.Gate` |
| `worktree.FailureKind` | `audit` · `lane_gate` · `plan_verify` · `bench` · `dispatch` · `contract` · `proxy_down` · `proxy_5xx` · `hook_p95` · `overlay_unknown_key` | unchanged |
| `worktree.NoticeKind` | `conflict` (the only value written today) | `Notice.Kind` string |
| `hook.SessionSource` | `startup` · `resume` · `clear` · `compact` | `Input.Source` string (values as Claude Code sends them; only `compact` is compared in code I read) |
| `hook.CompactTrigger` | `manual` · `auto` | `Input.Trigger` string |

### 1.3 Memory store: SQL DDL (proposed `user_version` 10)

```sql
-- KEEP, changed: CHECK enums; per-doc import stamps move in from meta('stat:'/'render:'); parsed frontmatter columns.
CREATE TABLE docs(
  path        TEXT PRIMARY KEY,                                   -- DocID
  kind        TEXT NOT NULL CHECK(kind IN ('bank','archive','note','record')),
  grammar     TEXT NOT NULL CHECK(grammar IN ('dated','bullets','sections','whole')),
  header      TEXT NOT NULL,                                      -- exact bytes, for the byte-equal export
  hidden      TEXT,
  frontmatter TEXT,                                               -- exact bytes; the columns below are its parsed view
  note_type   TEXT,                                               -- EntryType of a note; NULL for bank/archive
  class       TEXT CHECK(class IS NULL OR class IN ('correction','preference','process','tooling')),
  pinned      INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1)),
  description TEXT,
  modified    TEXT,                                               -- RFC3339 UTC
  stat        TEXT,                                               -- "size:mtime_ns" of the imported file
  render_sha  TEXT                                                -- sha256 of the bytes last imported or exported
);

-- KEEP, changed: id is set for every entry and unique store-wide; deleted -> state; type and times are columns.
CREATE TABLE entries(
  rowid      INTEGER PRIMARY KEY,                                 -- kept: entries_fts content_rowid
  id         TEXT NOT NULL UNIQUE CHECK(length(id) = 8 AND id NOT GLOB '*[^0-9a-f]*'),  -- EntryID
  uid        TEXT NOT NULL UNIQUE,                                -- EntryUID, internal, unchanged
  doc        TEXT NOT NULL REFERENCES docs(path),
  seq        INTEGER NOT NULL,
  kind       TEXT NOT NULL CHECK(kind IN ('heading','bullet','whole')),
  type       TEXT NOT NULL CHECK(type IN ('decision','convention','progress','session','context','feedback',
               'reference','knowledge','techdebt','report','handoff','worktree')),
  state      TEXT NOT NULL DEFAULT 'live' CHECK(state IN ('live','superseded','closed','archived','deleted')),
  title      TEXT NOT NULL DEFAULT '',                            -- first line without marks, date or id marker
  lines      TEXT NOT NULL,
  date       TEXT NOT NULL DEFAULT '',                            -- YYYY-MM-DD of a dated heading
  area       TEXT NOT NULL DEFAULT '',                            -- most-linked pkg, denormalised for FTS
  version    INTEGER NOT NULL CHECK(version >= 1),                -- Rev
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  weight     REAL NOT NULL DEFAULT 1.0 CHECK(weight > 0),         -- learned usefulness, the decay ceiling
  last_access TEXT,                                               -- folded from the access log by Consolidate
  UNIQUE(doc, seq)
);

-- ADD: old names of an entry, so no derived ref or hand-written slug stops resolving.
CREATE TABLE entry_alias(
  alias TEXT PRIMARY KEY,                                         -- z+8 hex content ref at migration time, or a slug
  entry TEXT NOT NULL REFERENCES entries(id),
  kind  TEXT NOT NULL CHECK(kind IN ('zref','slug'))
);

-- ADD: every relation of an entry; the scope filter for recall.
CREATE TABLE links(
  src      TEXT NOT NULL REFERENCES entries(id),
  rel      TEXT NOT NULL CHECK(rel IN ('supersedes','about','from','cites','promoted-to')),
  dst_kind TEXT NOT NULL CHECK(dst_kind IN ('entry','doc','tag','session','run','order','stage','dispatch',
             'plan','task','pkg','file','sym','commit','rule')),
  dst      TEXT NOT NULL,
  at       TEXT NOT NULL,
  PRIMARY KEY(src, rel, dst_kind, dst)
);
CREATE INDEX links_dst ON links(dst_kind, dst, rel);

-- KEEP, changed: title column so BM25 weights the title (3.0) without the custom index.
CREATE VIRTUAL TABLE entries_fts USING fts5(title, lines, area, doc UNINDEXED,
  content='entries', content_rowid='rowid');
-- triggers entries_ai / entries_ad / entries_au: as today, plus the title column.

-- KEEP the name, change the key: rowids are reused by imports, EntryIDs are not. embed_rows folds into it.
CREATE TABLE vectors(
  entry     TEXT NOT NULL REFERENCES entries(id),
  model     TEXT NOT NULL,
  dim       INTEGER NOT NULL,
  rev       INTEGER NOT NULL,                                     -- the entry Rev the vector was made from
  hash      TEXT NOT NULL,                                        -- sha256 of the embedded text
  vec       BLOB NOT NULL,                                        -- little-endian float32, L2-normalised
  minted_at TEXT NOT NULL,
  PRIMARY KEY(entry, model)
);
-- KEEP unchanged: embed_meta (one row: schema, model, dim, dim_at, minted_at), embed_claim (one row mint claim).
-- DROP after the copy: embed_rows(id, root, hash, block_hash, vec) -> vectors.

-- NOT added: an access table. Access stays an append-only JSONL log written on the prompt path (section 2);
-- Consolidate folds it into entries.weight and entries.last_access.

-- KEEP, changed: entry by EntryID, state enum, dead peer columns dropped.
CREATE TABLE conflicts(
  id           INTEGER PRIMARY KEY,
  kind         TEXT NOT NULL CHECK(kind IN ('deleted-outside','both-changed','changed-during-export')),
  doc          TEXT NOT NULL,
  entry        TEXT,                                              -- EntryID; NULL for a doc-level conflict
  base_version INTEGER,
  payload      TEXT NOT NULL,                                     -- the held copy
  at           TEXT NOT NULL,
  state        TEXT NOT NULL DEFAULT 'open' CHECK(state IN ('open','closed'))
);
-- KEEP unchanged: conflict_archive(peer_origin, peer_seq, doc, id, lines, at) — text kept by v9, read-only.

-- ADD: dream's proposals, replacing the jsonl block inside knowledge/feedback-candidates.md.
CREATE TABLE candidates(
  id          TEXT PRIMARY KEY CHECK(id GLOB 'fc-[a-z0-9]*'),
  status      TEXT NOT NULL DEFAULT 'proposed' CHECK(status IN ('proposed','approved','enforced')),
  kind        TEXT NOT NULL CHECK(kind IN ('prose','hook','verb','test')),
  size        TEXT NOT NULL,                                      -- candidateSizes, unchanged
  target      TEXT NOT NULL,
  change      TEXT NOT NULL,
  repeats     INTEGER NOT NULL DEFAULT 0,
  evidence    TEXT NOT NULL,                                      -- JSON array of LinkRef
  enforced_by TEXT,                                               -- commit:<sha> or file:<path>:<line>
  at          TEXT NOT NULL
);

-- KEEP: meta(key PRIMARY KEY, value). Allowed keys after v10: 'imported_schema', 'entries', 'embed_import'.
```

| Table | Verdict | Reason |
| --- | --- | --- |
| `docs` | keep, change | whole-file grammar gets one name; the per-doc `stat:`/`render:` rows in `meta` are doc facts and are deleted with the doc already (`dropDocStmts`) |
| `entries` | keep, change | `id` is empty for most rows today (only three files mint one); state and type stop being re-derived from text on every read |
| `entry_alias` | add | `z` refs and slugs appear in plans, op logs and transcripts; they must keep resolving |
| `links` | add | supersession, code scope and orchestration provenance are parsed from prose or not stored |
| `entries_fts` | keep, change | title weighting inside sqlite makes phrase-first BM25 one query |
| `vectors` | keep, re-key | written by nothing today; rowid keys are reused by re-imports (`shadowClear`) |
| `embed_rows` | fold into `vectors` | same data keyed by a block id that changes with the text |
| `embed_meta`, `embed_claim` | keep | the claim is an existing mint lease, not a new lock |
| `access` | not added | it would put a sqlite write on every prompt; the log stays JSONL and is folded into two `entries` columns |
| `conflicts` | keep, change | `peer_origin`/`peer_seq`/`op` belong to the sync removed in v8 |
| `conflict_archive` | keep | holds text no live entry has |
| `candidates` | add | machine records wrapped in a Markdown file today |
| `meta` | keep, shrink | three typed keys remain |

`CHECK`s reject values no current writer produces; they are storage typing, not a policy (R40 unaffected). sqlite
cannot add a `CHECK` with `ALTER`, so v10 rebuilds `docs`, `entries`, `conflicts` by create-copy-rename inside the
existing `sqlite.Migrate` snapshot step, keeping `rowid` values.

### 1.4 Memory types

**`memory.Entry`** — one addressable unit of memory; the row and the API value. Replaces `DocEntry` (`doc.go:38`),
`memoryEntry` (`bank_segment.go:811`), `shadowEntry`, `entryRow`, `liveEntry`, `priorEntry`, `SearchHit`'s identity fields.

| Field | Go type | R/O | Meaning |
| --- | --- | --- | --- |
| `ID` | `EntryID` | R | minted by Go at insert |
| `UID` | `EntryUID` | R | internal row identity |
| `Doc` | `DocID` | R | parent document |
| `Seq` | `int` | R | 0-based position in the doc |
| `Kind` | `EntryKind` | R | how it starts |
| `Type` | `EntryType` | R | from the doc (bank file name or note `metadata.type`) |
| `State` | `EntryState` | R | default `live` |
| `Title` | `string` | O | first line, marks stripped |
| `Lines` | `[]string` | R | raw lines; export joins them unchanged |
| `Date` | `string` (`YYYY-MM-DD`) | O | dated headings only |
| `Rev` | `Rev` | R | compare-and-set token |
| `CreatedAt`, `UpdatedAt` | `time.Time` | R | UTC |
| `Weight` | `float64` | R | default 1.0 |
| `Links` | `[]Link` | O | loaded on demand |

**`memory.Doc`** — one Markdown file. Replaces `Doc` (`doc.go:48`), `shadowDoc`, `loadedDoc`, `bankDoc`.
Fields: `ID DocID` R · `Kind DocKind` R · `Grammar Grammar` R · `Front []string` O · `Meta NoteMeta` O (parsed `Front`)
· `Header string` O · `Hidden []string` O · `Entries []Entry` R.

**`memory.Link`** — one typed edge. Fields: `Src EntryID` R · `Rel LinkRel` R · `Dst LinkRef` R · `At time.Time` R.
Replaces `ref` parsing of `Supersedes`/`Replaced by` lines (`bank_supersede.go`), `deriveArea` (`shadow.go:83`),
`HandoffFile{Path, Symbol}`.

**`memory.NoteMeta`** — validated frontmatter of a note (section 5.1 gives the YAML). Replaces the ad-hoc readers
`topicFrontmatter` (`bank_segment.go:692`), `frontmatterValue`, `meta["pinned"]`/`meta["modified"]` (`bank_region.go:124`).

| Field (YAML key) | Go type | R/O | Meaning |
| --- | --- | --- | --- |
| `name` | `string` | R | equals the file stem |
| `description` | `string` | R | one line, ≤ 160 runes; the MEMORY.md hook text |
| `metadata.type` | `EntryType` | R | one of `feedback`, `reference`, `knowledge`, `techdebt`, `decision`, `convention`, `report`, `handoff` |
| `metadata.class` | `FeedbackClass` | O | only with `type: feedback` |
| `metadata.pinned` | `bool` | O | default false; only `true` pins |
| `metadata.id` | `EntryID` | O | Go-written on first import |
| `metadata.created`, `metadata.modified` | RFC3339 | O | Go-written |
| `metadata.origin_session` | `session.ID` | O | reads `originSessionId` too |
| `metadata.about` | `[]LinkRef` | O | kinds `pkg`, `file`, `sym`, `plan`, `task`, `rule` |
| `metadata.supersedes` | `[]EntryID` | O | |
| `metadata.node_type` | const `memory` | O | tolerated: 68 existing files carry it; never written by Go |

Validation reports through `memory review` and `memory fmt --check`; an unknown key is kept byte-for-byte and listed,
never refused, and a note with an invalid value still imports with the column left `NULL`.

Two older dialects are read and mapped, never rewritten: the flat knowledge form (`title` → the body's H1, `summary` →
`description`, `type: concept|data` → `metadata.type: knowledge`, `tags`, `created`; 2 of 7 `knowledge/` files) and the
techdebt header the review loop writes (`metadata.node_type`, `metadata.type: project`,
`internal/dev/review/loop/reviewtechdebt.go:82`).

**`memory.Op`** — one proposed change (the write unit). Same struct as today (`ops.go:47`) with three changes.

| Field (json) | Go type | R/O | Meaning | Change |
| --- | --- | --- | --- | --- |
| `op` | `OpName` | R | | — |
| `target` | `Target` | O (R for `add`) | routes to a doc | — |
| `section` | `Section` | O | `add` into a sections file | — |
| `id` | `EntryID` | R for `update`, `supersede`, `close` | | was `z?[0-9a-f]{8}`; a `z` ref or slug alias still resolves through `entry_alias` |
| `read` | `Rev` (`int`) | R with `id` | the revision the writer saw | was a content ref string |
| `title` | `string` ≤ 1200, one line | O | | — |
| `text` | `string` ≤ 1200 | O | | — |
| `reason` | `CloseReason` | R for `close` | | — |
| `by` | `EntryID` | R with `superseded-by` | | — |
| `links` | `[]LinkRef` ≤ 8 | O | `about` links for the new or updated entry | **new** |
| `tag` | `TagID` | O | the reply tag this op records; Go writes a `from` link to it | **new** |
| `note` | `string` ≤ 200 | O | logged, never written | — |

**`memory.Batch`** — one answer. Fields: `schema int` R (=2) · `job JobID` O (Go fills) · `session session.ID` O (Go
fills) · `ops []Op` R, ≤ 60 · `candidates []Candidate` O, ≤ 10 · `plan_tasks []PlanTaskOp` O, ≤ 10. Go adds a `from`
link (`session:`, and `dispatch:` when the job ran under one) to every applied `add`/`supersede`; the model never
writes provenance. Replaces `Batch` (`ops.go:61`); `BatchSchema()` is regenerated from the struct as today.

**`memory.OpResult`** — fields `ref OpRef` R · `op Op` R · `entry EntryID` O · `rev Rev` O · `outcome OpOutcome` R ·
`reason OpReason` O · `detail string` O. Replaces `OpResult` (`ops.go:85`).

**`memory.PlanTaskOp`** — unchanged (`ops.go:73`): `plan`, `id`, `action` (`done` | `strike`), `sha`, `reason`
(`plans.StrikeReasons`), `evidence`. **`memory.Candidate`** — the `candidates` row; replaces `candidate` (`doctor.go:505`).

**`memory.RecallRequest`** — one recall ask from a hook or the CLI. Replaces the argument lists of
`PromptRecall(ctx, session, prompt)`, `AgentRecall(ctx, session, task)`, `SearchOptions` (`verbs.go:32`).

| Field | Go type | R/O | Meaning |
| --- | --- | --- | --- |
| `ID` | `RecallID` | R | minted by the caller |
| `Kind` | `RecallKind` | R | |
| `Session` | `session.ID` | O | empty for CLI |
| `ToolUse` | `hook.ToolUseID` | O | dispatch recall: the spawn it feeds |
| `Query` | `string` ≤ 2000 runes | R | |
| `Scope` | `RecallScope` | O | zero value = whole store |
| `Budget` | `RecallBudget` | R | defaults per kind below |
| `Semantic` | `bool` | O | allow the vector list |
| `Unseen` | `bool` | O | skip entries this session already got |
| `Explain` | `bool` | O | fill `Trace` |

`RecallScope`: `Types []EntryType` · `States []EntryState` (default `live`) · `Docs []DocID` · `Linked []LinkRef` (an
entry qualifies when it has a link to any of them: this is how a dispatch recall is scoped to `pkg:` of its owned files
or to `plan:` of its task) · `Since time.Time`.
`RecallBudget`: `Bodies int` · `Pointers int` · `Chars int`. Defaults: prompt 2 / 3 / 600, dispatch 0 / 3 / 1024,
search 0 / K / 0 (today's `recallBodies`, `recallPointers`, `recallTotalCapChars`, `recallK`, `agentRecallBlockCapBytes`).

**`memory.RecallResult`** — fields `ID RecallID` R · `Items []RecallItem` R (may be empty) · `Block string` O (the
rendered `<memory-recall>` text) · `Degraded string` O (why a rank source was missing, e.g. `vector: no embedder`) ·
`Trace *RecallTrace` O. Replaces the bare `string` of `PromptRecall`, `(block, ids)` of `AgentRecall`, `searchResult`,
`recallPick`.

**`memory.RecallItem`** — `Entry EntryID` R · `Doc DocID` R · `Rev Rev` R · `Mode RecallMode` R · `Text string` R ·
`Score float64` R · `Ranks map[RankSource]int` R (1-based; a missing key means the source did not return it) ·
`Matched int` O. Replaces `SearchHit` (`bank_segment.go:736`) and `recallCandidate` (`recall.go:895`).

**`memory.RecallTrace`** — `Terms []string` · `Sources map[RankSource]string` (`ok` or why absent) · `Rows
[]RecallItem` with every candidate and `Outcome string` (`picked`, `seen`, `below-floor`, `over-budget`). Replaces
`recallTrace` (`recall.go:906`).

**Ranking (the weighed options).** Order by reciprocal rank fusion, `score = Σ w_s / (60 + rank_s)` over `keyword`
(w 1.0), `vector` (w 1.0), `recency` (w 0.5); a source that returns nothing contributes nothing, so the formula is
unchanged with no embedder. `recency` ranks by `min(weight, exp(-λ · hours since last access))`, hours measured from
`last_access` (read from the versioned recall-stats cache on the prompt path) else `updated_at`; a pinned note's
recency value is 1. Decay only reorders: it never hides an entry from search, and Consolidate may use it to nominate
`archive` ops (today's 90-day cold rule, `recall_log.go:349-353`). `keyword` is BM25 (k1 1.5, b 0.75, title × 3) with exact-phrase hits ordered first.
Today's admission gates stay as filters before fusion (`recallMinTerms` 4, `recallMinMatched` 2–3, cosine admit 0.62),
because fusion alone always returns k items and an unrelated prompt must still inject nothing. What fusion removes:
the unnormalised-BM25 score floor (`recallScoreFloor`), the keyword/cosine blend weight and the two cosine
normalisation bounds (`recallKeywordWeight`, `recallCosineLow`, `recallCosineHigh`), three of which depend on the
embedding model. See D3, D4.

**API split.** `Remember(Batch) ([]OpResult, error)` is the only writer of entries (`BankStore.Apply` today).
`Recall(RecallRequest) RecallResult` is the only reader for hooks and CLI. `Consolidate(ConsolidateRequest) JobResult`
is dream: archive over caps, mark superseded, mint vectors, refresh generated files, propose candidates.

**`memory.Job`** — one queued background task. Replaces `job` (`queue.go:35`).
Fields (json): `schema int` R (=2) · `id JobID` R · `kind JobKind` R · `key string` R (coalescing key: session id for
`update`, `home` for `dream`) · `session session.ID` O · `trigger JobTrigger` R · `status JobStatus` R · `args []string`
O · `cwd string` O · `enqueued` R, `not_before` O, `started` O (RFC3339) · `attempts int` R (≤ 3).

**`memory.JobResult`** — one line per finished job. Replaces `updateResult` (`update.go:84`, key=value file),
`DreamResult` (`dream.go:734`), the runner's `JobResult` (`update.go:1088`).

| Field (json) | Go type | R/O | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | R | 1 |
| `job` | `JobID` | R | |
| `kind` | `JobKind` | R | |
| `session` | `session.ID` | O | |
| `trigger` | `JobTrigger` | R | |
| `status` | `JobStatus` | R | `completed`, `failed` or `stopped` |
| `outcome` | `JobOutcome` | O | with `completed` |
| `class` | `FailClass` | O | with `failed` |
| `reason` | `string` | O | first line of the failure, or `not due` |
| `fix` | `string` | O | the command that repairs it |
| `route` | `route.Resolved` | O | agent, provider, profile, model that answered (parent plan §1); replaces `Agent`, `Profile`, `Model`, `Primary`, `ran` |
| `local` | `bool` | O | local-model run |
| `at` | RFC3339 | R | finish time |
| `duration_ms` | `int64` | R | |
| `ops` | `map[OpOutcome]int` | O | counts |
| `changed` | `[]DocID` | O | docs the run modified |
| `archived` | `int` | O | |
| `log` | `string` | O | path |

**`memory.TagEvent`** — one reply tag. Fields (json): `schema int` R (=2) · `id TagID` R · `session session.ID` R ·
`seq int` R · `kind TagKind` R · `text string` R, ≤ 300 runes · `at` RFC3339 R. Replaces `TagEvent{Event, Text, At}`
(`update.go:1034`) and `tag` (`update.go:941`). Routing is a table, not prompt text: `decision` → `decisionLog`, `bug` →
`progress` / `Known Issues`, `next` → `activeContext` / `Next Steps`, `note` → `conventions`.

**Per-session state** — one folder per session, `sessions/<sid>/`, one typed JSON file per existing writer. Each file
keeps the lock it has today (stamp lock, tags lock, sidecar lock); one merged document would put four writers behind
one lock or lose updates, and the rename-based claims cannot live inside a file. Every struct carries `schema int` (=1).

| Type → file | Fields (json) | Replaces |
| --- | --- | --- |
| `memory.SessionRecord` → `session.json` | `session session.ID` R · `agent hook.Agent` R · `cwd` R · `root` R (launch repository) · `started` RFC3339 R · `dispatch DispatchID` O (set when the session is a dispatched leaf: the link into orchestration) · `parent session.ID` O | `root-<sid>` (one bare path) |
| `memory.UpdateStamp` → `gate.json` | `at` RFC3339 · `outcome GateOutcome` · `trigger JobTrigger` · `notes int` (not-saved notes shown, ≤ 3) · `covered int` (work units) · `catchups int` · `job JobID` O | `updateStamp` (`update_gate.go:157`): `<RFC3339>\|<bg\|n\|catchup>\|<edits>[\|<runs>]` |
| `memory.WorkCount` → `count.json` | `edits int` · `offset int64` · `sub_edits int` · `sub_bytes int64` · `turns int` | `countState` (`update_gate.go:232`): `edits\|offset\|subEdits:subBytes\|turns` |
| `memory.Cursor` → `tags.cursor.json` | `offset int64` · `seq int` | `tags-<sid>.jsonl.off` (bare integer) |
| `memory.CompactRecord` → `compact.json` | `trigger CompactTrigger` · `pct int` · `at` RFC3339 | `compactRecord` (`session_start.go:170`), `state/harness/compact/<sid>.json` |
| `memory.SeenSet` → `recall-seen.json` | `bodies []EntryID` · `pointers []EntryID` · `turn int` · `expand_shown bool` | `recall-seen/<sid>` (lines: 16-hex sums, `id:…`, `pid:…`, `turn:N`, `expand-shown`), `dispatch-recall-seen/<sid>` |
| `memory.HandoffMarker` → `handoff.pending.json` → `handoff.running.json` → `handoff.done.json` | `session` · `handoff HandoffID` · `at` RFC3339; the state is the file name | `handoff-<sid>` → `handoff-run-<sid>` → `handoff-<sid>.done`; the rename is the existing atomic claim |
| `memory.WatchClaim` → `watch.json` | `pid int` · `owner_start string` · `started` RFC3339; created once, its existence is the claim | `watch-<sid>` (`update_gate.go:547`) |

**`memory.AccessEvent`** — one line of the access log. Fields (json): `schema int` R (=1) · `at` RFC3339 R · `entry
EntryID` R · `kind RecallKind` R · `mode RecallMode` R · `session session.ID` O · `recall RecallID` O. Replaces the
text line `[session -- <sid> -- ]<RFC3339> -- <entry> -- <reason>` (`recall_log.go:47-61`).

**`memory.RecallStats`** — rebuildable fold of the access log, read on the prompt path. Fields: `schema int` R (=1) ·
`offsets map[string]int64` · `entries map[EntryID]{weight float64; injected, used int; last_access RFC3339}` ·
`pending map[session.ID]map[EntryID]int`. Replaces `recallLearning` (`recall_log.go:429`, unversioned, 8-hex keys).

**`memory.Handoff`** — typed session state for a resuming session; unchanged fields (`handoff.go:14-66`) plus
`schema int` (=1), `id HandoffID`, `kind HandoffKind`, `dispatch DispatchID` O, `task_ref LinkRef` O (`task:` kind);
`HandoffFile.Path`+`Symbol` are also written as `about` links.
Sub-types unchanged: `HandoffScope{Owns, Excludes, Authorized}`, `HandoffFile{Path, Symbol, Rev}`, `HandoffWork{What,
Commit, At, Corrects}`, `HandoffStatus{Rev, At, Checks, Blockers, NextOwner}`, `HandoffCheck{Command, Scope, Result}`,
`HandoffStep{Step, Needs}`. `CompactHandoff{SessionID, CWD, Trigger, Dispatches, Now}` and `HandoffDispatch{ID, Agent,
Model, Status, Brief, Started, Done}` stay as the PreCompact input; `HandoffDispatch.ID` becomes `DispatchID` and
`Status` the A4 dispatch status.

**`memory.UpdateAsk` / `memory.UpdateGate`** — the hooks → memory save boundary (section 1.7).

### 1.5 Hook input types (one struct per event)

Home: `internal/hooks/core`. Every event struct embeds `Base`. Decoding is lenient: an absent or wrong-typed key is the
zero value (what `Nested` returns today), unknown keys stay in `Base.Extra`; only what sets `Invalid` today sets it
(`input.go:77-100`, `shapeError`, `copilotArgs`).

"Vendors" lists the spellings the code reads or normalises (`input.go:106-215`); `claude` also stands for codex,
opencode and pi where they send Claude's key names (opencode and pi add `harness_agent`). A vendor not listed was not
seen in code; that is not proof the vendor never sends the key.

**`core.Base`**

| Field | Go type | Payload key by vendor |
| --- | --- | --- |
| `Session` | `session.ID` | `session_id` claude, codex, opencode, pi · `sessionId` copilot · `conversationId` gemini |
| `CWD` | `string` | `cwd` claude · `workingDirectory` copilot · `workspacePaths[0]` gemini |
| `Transcript` | `string` | `transcript_path` claude · `transcriptPath` copilot |
| `Event` | `Event` | `hook_event_name` claude · `hookEventName` gemini · none for copilot (argv names the event) |
| `PermissionMode` | `string` | `permission_mode` claude |
| `Agent` | `Agent` | env `HARNESS_HOOK_AGENT`, else `harness_agent` (opencode, pi), else copilot's shape, else `claude` |
| `AgentID` | `AgentID` | `agent_id` claude, codex · `agentId` |
| `AgentType` | `string` | `agent_type` claude (subagent type, e.g. `Plan`) |
| `Run` | `RunID` | minted at parse |
| `Raw` | `[]byte` | the payload |
| `Invalid` | `string` | why the payload could not be read |
| `Extra` | `map[string]json.RawMessage` | every unread key |

**Per-event structs** (fields beyond `Base`):

| Struct | Field | Go type | Payload key | Vendors |
| --- | --- | --- | --- | --- |
| `PreToolUse` | `Tool` | `string` (canonical, Claude's name) | `tool_name` · `toolName` · `toolCall.name` | claude, codex · copilot · gemini |
| | `ToolUse` | `ToolUseID` | `tool_use_id` | claude, codex |
| | `Input` | `ToolInput` | `tool_input` · `toolArgs` (object or JSON string) · `toolCall.args` | claude, codex, opencode, pi · copilot · gemini |
| `PostToolUse` | `Tool`, `ToolUse`, `Input` | as above | as above | as above |
| | `Response` | `ToolResponse` | `tool_response` · `toolResult` | claude, codex · copilot |
| `PostToolUseFailure` | `Tool`, `ToolUse`, `Input` | as above | as above | claude |
| | `Error` | `string` | `error` | claude |
| `SubagentStart` | `Model` | `string` | `model` | codex |
| `SubagentStop` | `AgentTranscript` | `string` | `agent_transcript_path` | claude |
| | `StopActive` | `bool` | `stop_hook_active` | claude |
| | `LastMessage` | `string` | `last_assistant_message` | claude |
| `SessionStart` | `Source` | `SessionSource` | `source` | claude, codex, gemini |
| | `Model` | `string` | `model` | codex |
| `UserPromptSubmit` | `Prompt` | `string` | `prompt` | claude, codex, copilot, opencode |
| `Stop` | `StopActive` | `bool` | `stop_hook_active` · `continuationActive` | claude · gemini |
| | `BackgroundTasks` | `int` | `len(background_tasks)` | claude |
| | `LastMessage` | `string` | `last_assistant_message` | claude |
| `SessionEnd` | `Reason` | `string` | `reason` | claude |
| `PreCompact` | `Trigger` | `CompactTrigger` | `trigger` | claude |
| `WorktreeCreate` | `Name` | `string` | `name` | claude |
| | `Branch` | `string` | `branch` | claude |
| | `Path` | `string` | `worktree_path` | claude |
| `WorktreeRemove` | `Path` | `string` | `worktree_path` | claude |

**`core.ToolInput`** — one struct, the union of the argument keys handlers read; unset fields are zero, `Other` keeps
the rest. One struct instead of an interface per tool: 11 tools share `file_path`, `command`, `prompt`.

| Field | Go type | Payload key (under `tool_input`) | Tools | Vendors |
| --- | --- | --- | --- | --- |
| `Command` | `string` | `command` · `CommandLine` · top-level `command` | Bash | claude, codex · gemini |
| `Description` | `string` | `description` | Bash, Agent | claude |
| `Timeout` | `int` (ms) | `timeout` | Bash (written by `bash-timeout`) | claude |
| `FilePath` | `string` (absolute after normalise) | `file_path` · `filePath` · `path` · `Path` | Write, Edit, MultiEdit, Read, NotebookEdit | claude · opencode · copilot · gemini |
| `Content` | `string` | `content` | Write | claude |
| `OldString`, `NewString` | `string` | `old_string`, `new_string` | Edit | claude |
| `ReplaceAll` | `bool` | `replace_all` | Edit | claude |
| `Edits` | `[]EditOp{Old, New string}` | `edits` | MultiEdit | claude |
| `NewSource` | `string` | `new_source` | NotebookEdit | claude |
| `Patch` | `string` | `patchText` · `patch` · `input` · `command` | apply_patch | opencode · codex |
| `Pattern` | `string` | `pattern` | Grep, Glob | claude |
| `Offset` | `int` | `offset` | Read | claude |
| `SubagentType` | `string` | `subagent_type` · `agent_type` | Agent, Task | claude · codex |
| `Prompt` | `string` | `prompt` | Agent, Task, WebFetch, spawn_agent | claude, codex |
| `Model`, `Effort` | `string` | `model`, `effort` | Agent, Task | claude |
| `ForkTurns`, `ForkContext` | `json.RawMessage` | `fork_turns`, `fork_context` | spawn_agent | codex |
| `Script`, `ScriptPath` | `string` | `script`, `scriptPath` | Workflow | claude |
| `Plan`, `PlanFilePath` | `string` | `plan`, `planFilePath` | ExitPlanMode | claude |
| `Message` | `string` | `message` | SubagentHandback | claude |
| `URL`, `Query` | `string` | `url`, `query` | WebFetch, WebSearch | claude |
| `AllowedDomains`, `BlockedDomains` | `[]string` | `allowed_domains`, `blocked_domains` | WebSearch | claude |
| `Other` | `map[string]json.RawMessage` | everything else | any | any |

Nine more map-index keys are read in `internal/hooks` (`text`, `kind`, `unit`, `to`, `tier`, `own`, `id`, `files`,
`body`); which tool owns each was not traced for this catalog. They stay reachable through `Other` and are assigned
fields in the first implementation task (Phase 0 inventory), so nothing is dropped.

**`core.ToolResponse`** — `Text string` (`tool_response` as a string, else `.output`, else `.content`:
`ToolResponseText`) · `Stdout string` (`.stdout`) · `FilePath string` (`.filePath`) · `Plan string` (`.plan`) ·
`BackgroundTaskID string` (`.backgroundTaskId`) · `Failed bool` (`.success == false`, `.is_error == true`,
`toolResult.resultType != "success"`, or the `apply_patch verification failed` prefix: `ToolFailed`) ·
`Raw json.RawMessage` (for `secrets-out`, `web-tavily`, `review-handback`, `codex-routing-result`, which walk the whole
object). Vendors: claude, codex; copilot through `toolResult`.

Replaces: `core.Input` and its accessors `Nested`, `Field`, `ToolInput`, `ToolCommand`, `ToolPath`, `EditedPaths`,
`SubagentID`, `ToolResponseText`, `ToolFailed`, `CanonicalTool` (`input.go`), which become methods on the typed structs.

### 1.6 Hook output, declaration and records

**`core.Result`** — what one module returns; the dispatcher merges them.

| Field | Go type | R/O | Meaning | Replaces |
| --- | --- | --- | --- | --- |
| `Decision` | `Decision` | R | default `allow` | `Decision` int + `Verdict` string |
| `Rule` | `string` | O | code-constant id of what decided (`relay-not-run`, `receipt`; default the module name) | `Rule` (unchanged); with `Effects()` it carries what the verdict words `refused`, `passed` said |
| `Reason` | `string` | O | shown to the model or user | same |
| `Context` | `string` | O | model-visible, ≤ 9500 chars merged | same |
| `SystemMessage` | `string` | O | user-visible | same |
| `UpdatedInput` | `*ToolInput` | O | PreToolUse; effect `rewrite-input` | `map[string]any` |
| `UpdatedOutput` | `json.RawMessage` | O | PostToolUse; effect `rewrite-output` | `UpdatedToolOutput map[string]any` |
| `Floor` | `bool` | O | a block no leaf loosening may lift | same |
| `Raw` | `*RawExit{Stdout, Stderr string; Code int}` | O | worktree group only | `Stdout`, `Stderr`, `ExitCode` |
| `Legs` | `map[string]time.Duration` | O | telemetry | same |

`Result.Effects() []Effect` is computed from which fields are set; `Verdict` is removed. Merge order (strictest wins,
as `mergeDecision` today): `allow` < `ask` < `block`; a `Floor` block is not lowered by a later module.

**Per-vendor rendering of the decision** (from `core/output.go:39-172`; unchanged behaviour, typed input):

| Decision (+ effect) | Event | claude | codex | copilot | gemini (agy) | opencode, pi |
| --- | --- | --- | --- | --- | --- | --- |
| `allow` (+ `context`) | any | no output, or `hookSpecificOutput.additionalContext` | same | `{additionalContext}` | none; SessionStart `injectSteps[].systemMessage` | Claude's document |
| `allow` + `rewrite-input` | PreToolUse | `hookSpecificOutput.updatedInput` | same plus `permissionDecision: allow` | not rendered | not rendered | Claude's document |
| `allow` + `rewrite-output` | PostToolUse | `hookSpecificOutput.updatedToolOutput` | the same document from `claudeDoc` (the field comment at `output.go:200` says Claude only: check at implementation) | not rendered | `{}` | Claude's document |
| `ask` | PreToolUse | `permissionDecision: ask` + reason | `deny` + reason | `permissionDecision: deny` + reason | `{decision: deny, reason}` | pi: only an allow with its path runs; opencode's plugin blocks |
| `block` | PreToolUse | `permissionDecision: deny` + reason | same | `permissionDecision: deny` | `{decision: deny, reason}` | Claude's document |
| `block` | Stop, SubagentStop, other | reason on stderr, exit 2 | same | exit 2 (advisory unless `Blocks`) | Stop: `{decision: continue, reason}`, exit 0 | Claude's document |

**`settings.Spec`** — one module on one event (the declaration schema). Replaces `EventSpec` (`hookspec.go:62`).

| Field | Go type | R/O | Meaning | Replaces |
| --- | --- | --- | --- | --- |
| `Module` | `ModuleName` | R | `claude-code hook <Event> --<Module>` | `Name` |
| `Event` | `Event` | R | | `Event` string |
| `Matcher` | `string` | O | `\|`-separated canonical tool names; empty = every tool | same |
| `Budget` | `time.Duration` | R | handler deadline | same |
| `Blocks` | `bool` | O | a `block` is binding on agents whose other hooks are advisory | same |
| `Applies` | `[]Applies{Agent Agent; Surface Surface}` | R | every place it runs, Claude included (`{claude, native}`, `{claude, launch}`) | the four mechanisms `Agents`, `Hosted`, `Plugin`, and `AgentOnly` + `launchGroups` |
| `Uses` | `[]Boundary` | O | the boundary calls the module makes, so the DAG in section 3 is readable from the registry | none |
| `StatusMessage` | `string` | O | | same |
| `Async` | `string` | O | matcher alternatives run in the background entry | same |
| `FailExit` | `bool` | O | failed or overrun run exits 1 | same |
| `Raw` | `bool` | O | may return `Result.Raw` | same |
| `BlockJSON` | `[]Agent` | O | agents that also get the JSON deny on stdout | same |

**`settings.Group`** — `Name string` R · `Specs []Spec` R · `Process Process` R (`own` = today's `Gate: true`).
`AgentOnly` goes away: a spec with no `{claude, native}` row is not in `settings.json`. Replaces `Group`
(`hookspec.go:90`). `SpecsFor(agent, surface)` becomes a filter over `Applies`. Canonical tool names stay Claude's;
`toolAliases` (`input.go:274`: codex `apply_patch` → `Edit`; copilot `create` → `Write`, `view` → `Read`; gemini
`run_command` → `Bash`, `write_file` → `Write`, `edit_file` → `Edit`, `read_file` → `Read`) is the one mapping table. `Hook` and `MatcherGroup`
(`hookspec.go:250-261`) are Claude's rendered `settings.json` shape and stay as they are.

**`hooktelemetry.Run`** — one module run (telemetry line). Replaces `Row` and `telemetryLine` (`write.go:34-57`).
Fields (json): `schema` int R (=2) · `t` RFC3339 UTC R (local offset today) · `run` `RunID` R · `event` `Event` R ·
`module` `ModuleName` R · `agent` `Agent` R · `surface` `Surface` R · `ms` float R · `decision` `Decision` R ·
`effects` `[]Effect` O · `health` `Health` R · `sid` string O (8 chars today; D11) · `tool` string O · `rule` string O
· `n` int O, `hist` []int O (folded rows) · `cache` string O · `legs` map O · `build` string O.
`outcome` splits into `decision` and `health`; `verdict` folds into `decision` + `effects` + `rule`.

**`worktree.Failure`** — unchanged fields (`failures.go:69`) with: `v` → `schema` (=2), `time` (unix s) → `at`
RFC3339, `state` → `JobStatus`, `id` typed `FailureID`, `job` typed `DispatchID`.
**`worktree.Ask`** — unchanged (`asks.go:22`) with `ts` → `at`, `status` → `OpenState`, `schema` 2.
**`worktree.Claim`** — unchanged (`sessions.go:32`, written by `wthook.claim`) with `ts` → `at`, `agent_id` typed
`AgentID`, add `session session.ID` (today only in the file name), `schema` 2.
**`worktree.Notice`** — unchanged (`sessions.go:703`) with `ts` → `at`, `kind` typed `NoticeKind`, `schema` 2.
**`dispatchhook.CodexRoute`** — `codexRouteRecord` unchanged; `at` unix ms → RFC3339 at schema 2.

### 1.7 Boundary types

| Boundary | Call today | Typed request → result |
| --- | --- | --- |
| hooks → memory: session start | `memory.StartSession(sid, cwd, now, mark)` (`memhook/memory.go:46`) | `SessionRecord` (+ `Source SessionSource`) → `StartContext{Text string; Resume *Handoff; Advice []string; Dream JobID}` |
| hooks → memory: prompt recall | `memory.PromptRecall(ctx, sid, prompt)` (`memhook/memory.go:151`) | `RecallRequest{Kind: prompt, Unseen: true, Semantic: false}` (today's value; D3 decides whether it turns on) → `RecallResult`; the hook returns `Result{Context: Block}` |
| hooks → memory: dispatch recall | `memory.AgentRecall(ctx, sid, task)` (`dispatchhook/effort.go:388`, `:405`; `agent/ask/memory.go:55`) | `RecallRequest{Kind: dispatch, ToolUse, Scope.Linked: pkg: of the brief's owned files}` → `RecallResult`; `Block` is appended to the spawn prompt |
| hooks → memory: tags | `recordTags(sid, transcript, now)` (`memhook/tags.go:22`) | `[]TagEvent` appended; `Cursor` (`tags.cursor.json`) advanced |
| hooks → memory: save | `memory.UpdateIfNew(UpdateRequest, trigger, now) gateResult` (`memhook/memory.go:202`, `:214`, `compact.go:95`) | `UpdateAsk{Session, Transcript, CWD, Trigger JobTrigger}` → `UpdateGate{Outcome GateOutcome; Job JobID; Note string}` (`noted` is today's `Blocked`: a not-saved note, nothing is blocked) |
| hooks → memory: checkpoint | `memory.DispatchCheckpoint(req, handoff, now) bool` (`memhook/checkpoint.go:78`, `compact.go:65`) | `CheckpointAsk{UpdateAsk; Pct int; Handoff bool}` → `UpdateGate` |
| hooks → memory: compaction | `WriteCompactRecord`, `WriteCompactHandoff(ctx, CompactHandoff)` (`compact.go:24`, `:103`) | `CompactRecord` (`compact.json`); `CompactHandoff` → `HandoffID` + `HandoffMarker` |
| hooks → orchestration: slot | `inflight.TryClaim(Claim{Owner, ID, Account, N, Transcript}, lim)` (`dispatchhook/leaves.go:77`) | `SlotClaim{Owner int; ID ToolUseID; Session; Account string; N int}` → `(held bool, Snapshot)`; recorded for display, never refuses a spawn (comment at `leaves.go:77`) |
| hooks → orchestration: plan task | `docs.ClaimPlanTask(in *core.Input, id, plan)` (`docs/plantick.go:391`) | `PlanTaskClaim{Plan string; Task TaskID; Session; ToolUse ToolUseID}` → `error` (reported on stderr, not a decision) |
| hooks → orchestration: lane queue | `train.ListQueue(ctx, mainDir, target)` (`lane/laneland.go:224`, `wthook/route.go:109`) | `LaneQueueQuery{MainDir, Target string}` → `[]train.QueueItem` (A4's type, read-only here) |
| hooks → orchestration: file claims | `worktree.ScanClaims` | `ClaimQuery{Repo, Session; Paths []string}` → `[]ClaimHit` |

---

## 2. Carrier table

`MS` = `state/harness/memory/`, `HS` = `state/harness/`. "Reg." = name to register in `internal/platform/schemas`.

| Artifact | Path pattern | Format | Why this format | Single writer | Readers | Version key | Reg. |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Memory store | `state/memory.db` | sqlite | joined and ranked queries, `CHECK`ed enums | `shadow.sqlBankStore` under the bank lock | recall, search, export, doctor | `PRAGMA user_version` (10) | `memory-store` (Store, `Probe`) — **missing today** |
| Bank files | `memory/{activeContext,progress,decisionLog,conventions,sessionHistory}.md` | Markdown, no frontmatter | read by people and loaded into prompts | export from the db; an outside edit is imported first | Claude's loader, people | `docs.render_sha` | `memory-bank` (Derived) |
| Archives | `memory/archive/<name>-<yyyy-mm>.md` | Markdown | same grammar as their source | export | search | same | same row |
| Notes | `memory/{feedback,notes,knowledge,techdebt}/<name>.md` | Markdown + YAML frontmatter | written by a person or model; Claude's native memory reads `name`/`description` | the author; Go writes only `metadata.id/created/modified` | import, recall, MEMORY.md build | `schema: 1` inside `metadata` | `memory-note` (Record) |
| Records | `memory/{reports,handoffs}/<yyyy-mm-dd>-<name>.md` | Markdown + frontmatter | prose findings | the author (generated handoffs: Go) | import, search | same | `memory-record` (Record) |
| Generated index | `memory/MEMORY.md`, `memory/catalog.md` | Markdown | the vendor loader needs a Markdown index | `memory index` | Claude's loader, people | first-line `Generated by` marker | `memory-index` (Derived) |
| Session record | `MS/sessions/<sid>/session.json` | JSON | machine state; the trace root | `memory-start` | every memory and hook record, sweep | `schema` 1 | `memory-session` (Record, one row for the folder's JSON files) |
| Update stamp | `MS/sessions/<sid>/gate.json` | JSON | machine state | the update gate under the existing stamp lock | memory hooks, doctor | `schema` 1 | same row |
| Work count | `MS/sessions/<sid>/count.json` | JSON | derived cache, written without fsync as today | `countWork` | the gate | `schema` 1 | same row |
| Tag log | `MS/sessions/<sid>/tags.jsonl` + `tags.cursor.json` | JSONL + JSON | append-only log and its read cursor | Stop hook (`recordTags`) under the existing tags lock | update job | `schema` 2 per line | `memory-tags` (Log) |
| Seen set | `MS/sessions/<sid>/recall-seen.json` | JSON | machine state | prompt and dispatch recall | recall | `schema` 1 | `memory-session` |
| Handoff marker | `MS/sessions/<sid>/handoff.{pending,running,done}.json` | JSON, state in the name | the rename is the atomic claim | steward (pending), worker (renames) | worker, doctor | `schema` 1 | `memory-session` |
| Watch claim, compact record | `MS/sessions/<sid>/watch.json`, `compact.json` | JSON | machine state | `spawnIdleWatcher`; PreCompact | sweep; next SessionStart | `schema` 1 | `memory-session` |
| Job queue | `MS/queue/<kind>-<key32>-<sha>.json` | JSON | one record per job; the name coalesces duplicates | enqueuer; the worker rewrites `status` | drain (`update --catchup`) | `schema` 2 | `memory-queue` (Record) |
| Job results | `MS/jobs-<yyyymm>.jsonl` | JSONL | append-only history; a monthly file removes today's keep-200 rewrite | the job worker at a terminal status | doctor, `memory review`, session start, dream due check | `schema` 1 per line | `memory-job-results` (Log) |
| Last update per session | `MS/sessions/<sid>/update.json` | JSON | the newest `JobResult` of the session, read by the gate | dispatcher (`pending`), worker (the rest) | gate, doctor | `schema` 1 | `memory-session` |
| Access log | `MS/access/<bank>.jsonl` (rotation as today) | JSONL | append-only, written on the prompt path | recall, search, show under the existing access lock | the stats fold | `schema` 1 per line | `memory-access` (Log) |
| Recall stats | `MS/recall-stats.json` | JSON | rebuildable cache | the fold (`recallLearning`'s owner) | recall | `schema` 1 | `memory-recall-stats` (Cache) |
| Job logs | `MS/<kind>-<stamp>.log`, `MS/watch-<sid>.log` | text | human-read child output | the worker | people | none (free text) | `memory-job-logs` (Derived) |
| Recall index | `MS/recall.idx` | binary segments | mmap-read on every prompt | `memory index` | recall | header version | `memory-recall-index` (Cache) |
| Query vectors | `MS/queryvec/<sha256>.vec` | binary float32 | 200-entry cache | recall | recall | `v2` in the hash prefix | `memory-queryvec` (Cache) |
| Legacy vectors | `MS/embeddings.db` | bbolt | imported once, kept | none | `importLegacyVectors` | `embedCacheSchema` | `memory-embeddings` (exists) |
| Catch-up heads | per `catchup.go:58` | JSON | cache | catch-up | catch-up | exists | `memory-catchup-heads` (exists) |
| Hook telemetry | `HS/hooks/telemetry-<yyyymmdd>.jsonl` | JSONL | append-only, daily file | hook process (`hooktelemetry.Record`) | `hook report`, dream | `schema` 2 per line | `hook-telemetry` (Log) — **missing today** |
| Claims | `HS/hooks/claims/<session>.jsonl` | JSONL | append-only | `worktree-claim` | claim check, `agents tree --files` | `schema` 2 | `claims` (exists) |
| Notices | `HS/notices/<session>.jsonl` | JSONL | inbox; drain removes delivered lines | senders | `worktree-busy` | `schema` 2 | `notices` (exists) |
| Failures | `HS/notices/failures/failures.jsonl` | JSONL | append-only broadcast | `ReportFailure` under the log lock | fix-now, lane worker | `schema` 2 (was `v`) | `failures` (Log) — **missing today** |
| Asks | `HS/worktree/asks/<session>.jsonl` | JSONL | append-only; last 64 KiB read | Stop hooks | `review-decide`, tree | `schema` 2 | `asks` (exists) |
| Codex routing | `HS/codex/routing-*.jsonl` | JSONL | audit log | codex hooks | codex route check | `schema` 2 | `codex-routing` (exists) |
| Hook declaration | `internal/platform/settings/hookspec.go` | Go literal | compiled, type-checked, one authoring surface | a developer | settings render, dispatcher, `SpecsFor` | none (code) | — |
| Prompts, templates | `internal/assets/memory/{prompts,templates}/*` | Markdown / Go template | human-authored, embedded | a developer | update, dream, export | none (code) | — |

Renamed into `MS/sessions/<sid>/` with typed content: `stamp-<sid>`, `count-<sid>`, `root-<sid>`, `watch-<sid>`,
`handoff-<sid>` and its `-run-`/`.done` forms, `tags-<sid>.jsonl` and `.off`, `recall-seen/<sid>`,
`dispatch-recall-seen/<sid>`, `update-results/update-result-<sid>`, `HS/compact/<sid>.json`. Lock files move with
their data file in the same commit; none is added or removed. Readers accept the old names for one release.
Replaced: `dream-results.jsonl` (→ `jobs-<yyyymm>.jsonl`), `access/home.log` (→ `access/home.jsonl`),
`recall-learning.json` (→ `recall-stats.json`). `MS/embeddings.db` is kept: `importLegacyVectors` states the file is
never deleted (`shadow/vectors.go:98`).

---

## 3. DAG

### 3.1 One memory entry's life

```mermaid
flowchart LR
  A[assistant reply line] -->|TagKind + text| B(TagEvent)
  B -->|JSONL append| C[(sessions/sid/tags.jsonl)]
  S[Stop / SessionEnd / PreCompact] -->|UpdateAsk| G{update gate}
  G -->|Job pending| Q[(queue/*.json)]
  Q -->|Job active| W[update worker]
  C -->|unconsumed TagEvents| W
  W -->|Batch schema 2| R[Remember]
  R -->|Op validated, Rev checked| E[(entries + links)]
  R -->|OpResult| J[(jobs-yyyymm.jsonl)]
  E -->|export, byte-equal| M[decisionLog.md]
  E -->|index| I[(entries_fts, recall.idx, vectors)]
  P[UserPromptSubmit] -->|RecallRequest| RC[Recall]
  I --> RC
  RC -->|RecallResult.Block| H[hook Result.Context]
  RC -->|AccessEvent| X[(access/home.jsonl)]
  X -->|fold| ST[(recall-stats.json)]
  ST --> RC
  H --> N[later prompt]
```

| # | From → to | Edge type | Carrier | Writer |
| --- | --- | --- | --- | --- |
| 1 | reply line → tag event | `TagEvent` | `sessions/<sid>/tags.jsonl` | `memory-update` Stop hook (`recordTags`) |
| 2 | Stop → gate | `UpdateAsk` → `UpdateGate` | in process; `sessions/<sid>/gate.json` | `memhook.Stop` |
| 3 | gate → job | `Job` (`pending`) | `queue/update-<key>.json` | `UpdateIfNew` |
| 4 | job → batch | `Batch` (model answer against `BatchSchema()`) | in process | update worker |
| 5 | batch → row | `Op` → `OpResult`; `Entry`, `Link` | `memory.db` | `Remember` |
| 6 | job → result | `JobResult` | `jobs-<yyyymm>.jsonl`; `sessions/<sid>/update.json` | update worker |
| 7 | row → export | `Doc` render | `decisionLog.md` | `ExportGuardLocked` |
| 8 | row → index | fts row, segment, vector | `entries_fts`, `recall.idx`, `vectors` | triggers; `memory index`; embed job |
| 9 | prompt → recall | `RecallRequest` → `RecallResult` | in process | `memory-recall` hook |
| 10 | recall → prompt | `Result.Context` | vendor stdout document | dispatcher `Emit` |
| 11 | recall → access | `AccessEvent`; `SeenSet` | `access/home.jsonl`; `sessions/<sid>/recall-seen.json` | `Recall` |
| 12 | access → stats → row | `RecallStats`; `entries.weight`, `last_access` | `recall-stats.json`; `memory.db` | the fold; `Consolidate` |
| 13 | session → orchestration | `SessionRecord.dispatch` (a leaf's session names its `DispatchID`); the entry's `from session:` link | `sessions/<sid>/session.json`; `links` | `memory-start`; `Remember` |

Worked example (placeholder ids):

1. Session `805154aa-4c5c-4edb-b904-171e5cd35cfa` replies with the line
   `DECISION: vectors are keyed by entry id, not rowid — rowids are reused on re-import`.
2. Stop writes `{"schema":2,"id":"805154aa-…:t17","session":"805154aa-…","seq":17,"kind":"decision","text":"vectors
   are keyed by entry id, not rowid — rowids are reused on re-import","at":"2026-12-04T08:00:11Z"}`.
3. The gate returns `UpdateGate{Outcome: dispatched, Job: "job-20261204T080012.003-update"}`; the queue file holds
   the job with `status: pending`, `trigger: stop`.
4. The worker sets `active`, lists unconsumed tags and current entries (each with `id` and `rev`), and the model
   answers `{"schema":2,"ops":[{"op":"add","target":"decisionLog","title":"Vectors keyed by entry id","text":"rowids
   are reused on re-import","tag":"805154aa-…:t17","links":["pkg:internal/memory/shadow","sym:internal/memory/shadow.sqlVectors"]}]}`.
5. `Remember` returns `{"ref":"job-20261204T080012.003-update/b1#0","entry":"3f9a1c04","rev":1,"outcome":"applied"}`
   and writes the entry (`doc` `decisionLog.md`, `type` `decision`, `state` `live`) and four links: `about
   pkg:internal/memory/shadow`, `about sym:internal/memory/shadow.sqlVectors`, `from tag:805154aa-…:t17`, `from
   session:805154aa-…`.
6. `JobResult{job: "job-20261204T080012.003-update", status: "completed", outcome: "changed", ops: {"applied":1},
   changed: ["decisionLog.md"]}`.
7. Export writes `## 2026-12-04 — Vectors keyed by entry id <!-- id:3f9a1c04 -->` at the top of `decisionLog.md`.
8. Two days later a prompt in another session asks about re-keying embeddings. `RecallRequest{ID:
   "rc-20261206T101500.220-p", Kind: prompt, Query: …, Unseen: true}` returns one item: `Entry 3f9a1c04`, `Mode
   body`, `Ranks {keyword: 1, recency: 4}`, `Score` 1/61 + 0.5/64 = 0.0242, `Degraded: "vector: not requested"`.
   With an embedder and `Semantic: true` the same entry at vector rank 2 scores 1/61 + 1/62 + 0.5/64 = 0.0403.
9. The hook returns `Result{Decision: allow, Context: "<memory-recall>…3f9a1c04 · Vectors keyed by entry id…"}`
   (effect `context`); one `AccessEvent` (`kind prompt`, `mode body`, `recall rc-20261206T101500.220-p`) is appended
   and `3f9a1c04` joins the session's `SeenSet.bodies`.
10. Trace back from `3f9a1c04`: its `from` links name tag `805154aa-…:t17` and session `805154aa-…`; that session's
    `session.json` has no `dispatch`, so it is a root session. Had a dispatched leaf written the entry, `dispatch:
    20261204T081733.481-gemini` in its `session.json` continues the trace into the orchestration records.

### 3.2 One hook invocation

```mermaid
flowchart LR
  V[vendor payload on stdin] -->|bytes + argv event + HARNESS_HOOK_AGENT| P[parse]
  P -->|Base + per-event struct| D{dispatcher}
  REG[(settings.Registry: Group, Spec)] -->|specs for agent, surface, tool| D
  D -->|typed input, budget| M1[module: safety-scan]
  D -->|typed input, budget| M2[module: rtk-rewrite]
  D -->|typed input, budget| M3[module: worktree-claim-check]
  M1 -->|Result| MG[merge: strictest Decision]
  M2 -->|Result| MG
  M3 -->|Result| MG
  MG -->|merged Result| RN[render for Agent]
  RN -->|stdout document, stderr, exit code| V2[vendor]
  MG -->|Run rows| T[(telemetry-yyyymmdd.jsonl)]
  M3 -.->|ClaimQuery| C[(claims/*.jsonl)]
```

| # | From → to | Edge type | Carrier |
| --- | --- | --- | --- |
| 1 | vendor → parse | raw JSON, event name (argv), agent (env or payload) | stdin |
| 2 | parse → dispatcher | `Base` + `PreToolUse` (or the event's struct) | in process |
| 3 | registry → dispatcher | `[]Spec` filtered by `Applies`, `Matcher` | compiled |
| 4 | dispatcher → module | typed input; context deadline = `Spec.Budget` − margin | in process |
| 5 | module → merge | `Result` | in process |
| 6 | merge → render | merged `Result` (`allow` < `ask` < `block`; rewrites composed per key, `composeInput`) | in process |
| 7 | render → vendor | vendor document (section 1.6 table) | stdout, stderr, exit code |
| 8 | merge → telemetry | `hooktelemetry.Run` per module | JSONL |

Worked example. Codex is about to run `git status` in `/Users/x/repo`:

1. Payload (codex, Claude key names): `{"session_id":"019ae1f2-0000-7000-8000-000000000001","hook_event_name":
   "PreToolUse","tool_name":"Bash","tool_use_id":"call_Ab12","tool_input":{"command":"git status"},"cwd":"/Users/x/repo"}`
   with `HARNESS_HOOK_AGENT=codex`.
2. Parse yields `PreToolUse{Base{Session: "019ae1f2-…", Agent: codex, Event: PreToolUse, Run:
   "hk-20261204T080102.114-PreToolUse"}, Tool: "Bash", ToolUse: "call_Ab12", Input: ToolInput{Command: "git status"}}`.
3. Specs for (`codex`, `native`, `Bash`): `safety-scan` (own process), `rtk-rewrite`, `docs-placement`,
   `guidance-path`, `worktree-claim-check`.
4. Results: `safety-scan` → `{Decision: allow}`; `rtk-rewrite` → `{Decision: allow, Rule: "rtk-rewrite",
   UpdatedInput: {Command: "rtk git status"}}`; the others → `{Decision: allow}`.
5. Merge: `allow` with effect `rewrite-input`.
6. Render for codex: `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow",
   "updatedInput":{"command":"rtk git status"}}}`, exit 0. The same result for claude omits `permissionDecision`; for
   gemini and copilot nothing is rendered (their `.rtkwrap` shims do the rewrite).
7. Telemetry: `{"schema":2,"t":"2026-12-04T08:01:02Z","run":"hk-20261204T080102.114-PreToolUse","event":"PreToolUse",
   "module":"rtk-rewrite","agent":"codex","surface":"native","ms":3.1,"decision":"allow",
   "effects":["rewrite-input"],"health":"ok","sid":"019ae1f2","tool":"Bash","rule":"rtk-rewrite"}` and one plain
   `allow` row per other module (folded per minute as today).

---

## 4. State machines

**`EntryState`**

| From | To | Trigger | Who |
| --- | --- | --- | --- |
| (none) | `live` | `Op add`, or import of a new block | `Remember`; import |
| `live` | `superseded` | `Op supersede`, or `close` with `superseded-by` | `Remember` (update or dream job, `memory remember --supersedes`) |
| `live` | `closed` | `Op close` with `done` or `stale` (not in a `dated` doc: append-only, as `opClose` today) | `Remember` |
| `live`, `superseded` | `archived` | `Op archive` past a cap (section-file entries past their cap are dropped with reason `dropped-cap`, as today) | Go-built batches only (`GoBatch`) |
| `live` | `deleted` | an outside edit removed the block (conflict `deleted-outside` recorded) | import |
| `closed`, `deleted` | `live` | the block reappears in an outside edit, or the conflict is resolved by restoring it | import; `memory shadow --conflicts --resolve` |
| `superseded`, `archived` | — | terminal for content; the row stays | — |

Migration: existing `deleted = 1` rows become `closed`; the column never recorded which of its two writers set it.

**`JobStatus`** (memory jobs; failure-work jobs use the same values)

| From | To | Trigger | Who |
| --- | --- | --- | --- |
| (none) | `pending` | enqueue (coalesces on `kind`+`key`) | hook gate, schedule, CLI |
| `pending` | `active` | a worker takes the job file | drain / spawned worker |
| `active` | `completed` | worker finished; sets `JobOutcome` | worker |
| `active` | `failed` | worker error; sets `FailClass` | worker |
| `active` | `pending` | worker lost (no result within `updateGrace`), `attempts` < 3 | catch-up sweep |
| `failed` | `pending` | retry when `class` is `quota` or `failed` and `attempts` < 3 | catch-up sweep |
| `pending`, `active` | `stopped` | a newer job with the same key replaces it, or the session's transcript is gone | enqueuer; sweep |
| `completed`, `stopped`; `failed` with `auth`/`budget` or 3 attempts | — | terminal | — |

Old `blocked` (a past update the removed permission gate refused) reads as `failed` with reason `blocked (legacy)`.

**`OpOutcome`** — terminal per op: `applied`, `unchanged`, `rejected`, `conflict`; set once by `Remember`. A
`conflict` refuses the whole batch and the worker retries once on a fresh listing, as today.

**`GateOutcome`** (`gate.json`, written only under the existing stamp lock): absent → `dispatched` (work at or over
the floor, spawn ok) · absent or `dispatched` → `noted` (uncovered work and the spawn failed; `notes` + 1, at most 3) ·
`noted` → `dispatched` (retry) · `dispatched` → `dispatched` (re-arm after 10 new units and 15 minutes,
`update_gate.go:28-34`) · any → `dispatched` with `trigger: catchup` (sweep).

**Handoff marker**: `pending` (steward writes) → `running` (worker renames) → `done` (worker renames). The rename is
the only transition.

**`hook.Decision`** — no transitions; one value per module run, merged by maximum. Who may return what:

| Decision | Who |
| --- | --- |
| `allow` | any module, with any effect it produces today |
| `ask` | modules that return `Ask` today (rendered as a refusal where the agent has no ask) |
| `block` | modules that return `Block` today; binding on non-Claude agents only where `Spec.Blocks` |

The typed form adds no module to any row (R40).

**`hook.Health`** — terminal per module run, set by the dispatcher: `ok`, `overrun`, `panic`; `dropped` is written
once per day file at the point it filled.

**`CandidateStatus`**: `proposed` (dream) → `approved` (`feedback approve <id>`, main, after the owner's yes) →
`enforced` (`feedback close <id> <sha|file:line>`, main; refused inside memory jobs, as today).

**`OpenState`**: ask `open` (Stop hook) → `closed` (a later line with the same id; `AskAll` closes the session's).
Conflict `open` (export or import detects it) → `closed` (`memory shadow --conflicts --resolve` or `--clear <path>`).

**Failure work** (`worktree.Failure.state` as `JobStatus`): `pending` (reported) → `active` (`SetFailureJob`) →
`completed` | `failed` (`SettleFailureJob`, only while the record still names that job).

---

## 5. Human-authored documents

### 5.1 Notes — `memory/{feedback,notes,knowledge,techdebt}/<name>.md`

```yaml
---
name: feedback-testing
description: Test scope is logical verification, not coverage waves
metadata:
  schema: 1
  type: feedback            # feedback | reference | knowledge | techdebt | decision | convention
  class: preference         # feedback only: correction | preference | process | tooling
  pinned: true
  id: 7b2c90a1              # Go-written
  created: 2026-11-16T09:12:00Z
  modified: 2026-12-03T18:40:10Z
  origin_session: 805154aa-4c5c-4edb-b904-171e5cd35cfa
  about: [pkg:internal/memory, rule:rules/testing-guidelines.md]
  supersedes: []
---
```

Body: `# Title`, then free prose; optional `## Why` and `## How to apply` sections for feedback notes. Links: plain
Markdown links, store-relative, with the entry id as fragment for an entry inside a bank file:
`[Vectors keyed by entry id](../decisionLog.md#3f9a1c04)`.

Why Markdown + YAML: a person edits it in an editor; Claude's native memory reads `name` and `description` from this
exact frontmatter; the `metadata:` nesting is what 149 existing notes and the vendor's own writer use, so the typed keys
go under it instead of beside it (a flat layout would fork the format: D5). Why not YAML-only files: the body is prose.

### 5.2 Bank files — the five typed files

No frontmatter (unchanged contract, `rules/persistent-memory.md`). Body per grammar: `decisionLog.md`,
`sessionHistory.md` `## YYYY-MM-DD — Title <!-- id:3f9a1c04 -->` blocks; `conventions.md` `- text <!-- id:… -->` bullets;
`activeContext.md`, `progress.md` the fixed `## Section` headings with bullets (no marker; identity is held in the db).
They are exports that accept edits: generated, yet a person may edit one and the edit is imported. Why Markdown: they are
loaded into prompts verbatim.

### 5.3 Handoffs — `memory/handoffs/<HandoffID>.md`

Frontmatter: `name`, `description`, `metadata.{schema, type: handoff, kind, id, session, dispatch, created, about}`
with `kind` a `HandoffKind`.
Body sections, in this order, rendered from `memory.Handoff`: `## Task`, `## Scope` (owns / excludes / authorized),
`## Files`, `## Discoveries`, `## Work done`, `## Status` (rev, checks, blockers, next owner), `## Next`.
`kind: compact` and `kind: session` mark the generated files (`-compact-`, `-session-`); a hand-written handoff needs
only `kind: topic` and prose. Why Markdown: the next session reads it as prose; the typed `Handoff` JSON is the merge form
(`MergeHandoff`) and is not stored separately.

### 5.4 Reports — `memory/reports/<yyyy-mm-dd>-<name>.md`

Frontmatter: `name`, `description`, `metadata.{schema, type: report, kind, created, origin_session, dispatch, about}`
with `kind` one of `review`, `implementation`, `audit`, `research` (`ReportKinds`, `bank_remember.go:497`). Body: free;
first section `## Verdict` (≤ 8 lines, the text a leaf returns). 14 of 5041 report files have frontmatter today; files
without it import as `type: report` with `NULL` metadata and are not rewritten.

### 5.5 Prompts and templates — `internal/assets/memory/prompts/*`, `templates/*.md`

Tracked, embedded, edited by a developer; no frontmatter. `.md` files are whole procedures (`update.md`, `dream.md`,
`init.md`, `promote.md`); `.tmpl` are Go templates filled from typed values (`session-tags.tmpl` from `[]TagEvent`,
`recall.tmpl` from `RecallResult`, `handoff.tmpl` from `Handoff`); `.txt` are fixed strings. Why not YAML: they are
prose instructions with at most a few substitutions.

### 5.6 Which Markdown files are authored, generated, or should stop existing

| File | Class | Why |
| --- | --- | --- |
| Notes (5.1), topic handoffs, reports | human- or model-authored | prose with judgment; the db indexes them |
| Bank files, archives | generated, edits accepted | the db is the truth; Markdown is the prompt-loadable view |
| `MEMORY.md`, `catalog.md` | generated | pointer lists derived from `docs` rows |
| `handoffs/*-compact-*.md`, `*-session-*.md` | generated | rendered from `CompactHandoff` / `Handoff` |
| `index.md` | should stop existing (D7) | an append-only pointer list that duplicates `catalog.md`; its hand-written pointers become `cites` links and `docs.description` |
| `knowledge/feedback-candidates.md` | should stop existing as data | a jsonl block inside Markdown; becomes table `candidates`, with a generated read-only view if wanted |
| `worktrees/<date>-<lane>.md` (2292 files) | A4's; flagged | a machine-written ledger; A4's catalog decides its carrier |
| `knowledge/direct-or-lane-times.md` | A4's; flagged | hook-written timing rows in Markdown |

---

## 6. Old → new mapping

**Ids**

| Old | Where | New |
| --- | --- | --- |
| `<!-- id:1a2b3c4d -->` (8 hex) | `doc.go`, three bank files | `EntryID`, same value; now minted for every entry and unique store-wide |
| `z1a2b3c4d` derived content ref | `ops.go` (`contentRef`, `Op.Read`) | identity → `EntryID`; compare-and-set → `Rev` |
| `<hex>-<slug>` alias | `ref.alias` | `entry_alias` kind `slug` |
| `entries.uid` 32 hex | `shadow/envelope.go:28` | `EntryUID`, unchanged, internal only |
| 16-hex block sum, `id:<hex>`, `pid:<hex>` lines | `recall-seen/<sid>` (`recall.go:804-860`) | `EntryID` in `SeenSet.bodies` / `.pointers` |
| 8-hex keys | `recall-learning.json` | `EntryID` keys in `recall-stats.json` |
| `entries.rowid` as vector key | `vectors.entry_rowid` | `vectors.entry` (`EntryID`) |
| `embed_rows.id` (block id) | `shadow/vectors.go:25` | `vectors.entry` |
| queue file name `<kind>-<key32>-<sha256>.json` | `queue.go` `jobName` | file name kept; `Job.id` `JobID` added |
| `update-<yyyymmdd>-<hhmmss.mmm>.log` | `MS/` | `<JobID>.log` |
| handoff `<date>-session-<id8>`, `<date>-compact-<id8>` | `update.go:1071`, `compact_handoff.go:50` | `HandoffID` (same strings, now typed) |
| tag: none | — | `TagID` |
| telemetry `sid` (8 chars), no run id | `hooktelemetry/write.go:77` | `sid` kept; `run` `RunID` added |
| `tool_use_id`, `agent_id` untyped | `core/input.go` | `ToolUseID`, `AgentID` |

**Status spellings**

| Old | Where | New |
| --- | --- | --- |
| update `pending` | `update.go:51` | `JobStatus` `pending` or `active` |
| update `ok` | | `completed` (+ `JobOutcome`) |
| update `failed` | | `failed` (+ `FailClass`) |
| update `blocked` | | `failed`, reason `blocked (legacy)` |
| update `bank_updated=true/false`, `typed=ok/fallback` | `update.go:84-93` | `JobOutcome` `changed` / `unchanged` / `fallback` |
| dream `ok` | `dream.go:727` | `completed` + `changed` |
| dream `noop` | | `completed` + `unchanged` (reason `not due` or `no bank change`) |
| dream `failed` | | `failed` |
| op outcome `ok` / `noop` / `failed` | `ops.go:85` | `OpOutcome` `applied` / `unchanged` / `rejected` |
| job class `auth`, `budget`, `quota`, `failed` | `update.go:1080` | `FailClass`, same values |
| stamp state `bg` / `catchup` / `<n>` | `update_gate.go:157` | `update.trigger` + `update.notes` |
| `gateResult.Blocked` | `update_gate.go:49` | `GateOutcome` `noted`; `FailedOpen` → `failed-open` |
| `entries.deleted` 0 / 1 | `shadow.go:36` | `EntryState` `live` / `closed` |
| struck title + `Replaced by` line | `bank_supersede.go` | `EntryState` `superseded` + `supersedes` link (the prose stays in `lines`) |
| `SearchHit.replaced` 0 / 1 / 2, `memoryEntry.archived`, `.superseded` | `bank_segment.go` | `EntryState` |
| `docs.grammar` `note` / `record` / `file` | `shadow.go:690` | `Grammar` `whole` |
| `entries.kind` `file` | `shadow.go:699` | `EntryKind` `whole` |
| entry type `topic` | `bank_segment.go:811` | `reference` |
| note type `project`, `user` | `RememberTypes` | `decision`, `convention` (CLI `--type` keeps both words as aliases) |
| candidate `""` / `approved` / `enforced` | `candidates.go:25` | `proposed` / `approved` / `enforced` |
| `conflicts.resolved` 0 / 1 | `shadow.go:44` | `OpenState` `open` / `closed` |
| conflict kind `envelope` | `shadow.go:61` | dropped after a zero-row check (D6) |
| access reason `prompt-recall inject`, `memory search`, `memory show` | `recall_log.go:33` | `RecallKind` `prompt`, `search`, `explain`; `dispatch` added |
| tag `DECISION:` `BUG:` `NEXT:` `NOTE:` | `update.go:952` | `TagKind` `decision` `bug` `next` `note` (the reply syntax is unchanged) |
| triggers `stop`, `pre-compact`, `session-end`; `manual`, `session-start`, `schedule` | `update_gate.go:36`, `verbs.go:432` | `JobTrigger` (one enum, same words, plus `catchup`) |
| hook `Decision` `Allow` / `Ask` / `Block` (int) | `core/output.go:175` | `Decision` `allow` / `ask` / `block` (named strings) |
| verdict `block`, `ask` | `core/output.go:184` | the `Decision` value |
| verdict `rewrite` | `core/output.go:187` | `allow` + effect `rewrite-input` or `rewrite-output` |
| verdict `held` | `core/output.go:188` | removed: declared, never set |
| verdict `refused` | `dispatchhook/leaves_receipt.go:67` | `allow` + effect `rewrite-input`, `Rule` `relay-not-run` (the hand-back is delivered, labelled unverified) |
| verdict `passed` | `dispatchhook/leaves_receipt.go:399` | `allow` + effect `message`, `Rule` `receipt` |
| local-offset timestamps | telemetry `t` (`hooktelemetry/write.go:169`), update receipt `time` (`update.go:144`) | RFC3339 UTC |
| telemetry `ok` | `hooktelemetry/write.go:23` | `decision` `allow`, `health` `ok` |
| telemetry `deny` | | `decision` `ask` or `block` from a `Blocks` module, `health` `ok` |
| telemetry `block` | | `decision` `block` from a non-`Blocks` module (`Spec.Blocks` is in the registry, so the row need not repeat it) |
| telemetry `overrun`, `panic`, `dropped` | | `health`, same words |
| failure `queued` / `running` / `done` / `failed` (comment: `landed`) | `failures.go:83` | `JobStatus` `pending` / `active` / `completed` / `failed` |
| ask `open` / `done` | `asks.go:34` | `OpenState` `open` / `closed` |
| `Group.Gate` | `hookspec.go:93` | `Process` `own` / `shared` |
| `EventSpec.Agents` / `Hosted` / `Plugin`, `Group.AgentOnly`, `launchGroups` | `hookspec.go:68-70`, `:94`, `launch.go:57` | `Applies[]{Agent, Surface}` with surface `launch` |

**State files**

| Old file | Format | New home |
| --- | --- | --- |
| `MS/stamp-<sid>` | `<RFC3339>\|<bg\|n\|catchup>\|<edits>[\|<runs>]` | `sessions/<sid>/gate.json` (`UpdateStamp`) |
| `MS/count-<sid>` | `edits\|offset\|subEdits:subBytes\|turns` | `sessions/<sid>/count.json` (`WorkCount`) |
| `MS/root-<sid>` | one path | `sessions/<sid>/session.json` (`SessionRecord.root`) |
| `MS/watch-<sid>` | claim file | `sessions/<sid>/watch.json` (`WatchClaim`) |
| `MS/handoff-<sid>` → `handoff-run-<sid>` → `handoff-<sid>.done` | one path; renamed to claim | `sessions/<sid>/handoff.{pending,running,done}.json` (`HandoffMarker`) |
| `MS/tags-<sid>.jsonl` | `{event,text,at}` lines | `sessions/<sid>/tags.jsonl`, `TagEvent` schema 2 |
| `MS/tags-<sid>.jsonl.off` | integer | `sessions/<sid>/tags.cursor.json` (`Cursor`) |
| `MS/update-results/update-result-<sid>` | `key=value` lines | `sessions/<sid>/update.json` (`JobResult`) and a line in `jobs-<yyyymm>.jsonl` |
| `MS/dream-results.jsonl` | `DreamResult` lines, unversioned, rewritten to keep 200 | `jobs-<yyyymm>.jsonl` (`kind: dream`) |
| `MS/queue/*.json` | `job` schema 1 | `Job` schema 2 (adds `id`, `status`, `session`, `trigger`) |
| `HS/compact/<sid>.json` | `{trigger,pct,at}` unversioned | `sessions/<sid>/compact.json` (`CompactRecord`) |
| `access/home.log` (+ rotations) | `[session -- <sid> -- ]<RFC3339> -- <entry> -- <reason>` text | `access/home.jsonl` (`AccessEvent`) |
| `MS/recall-seen/<sid>`, `dispatch-recall-seen/<sid>` | mixed lines: sums, `id:`, `pid:`, `turn:N`, `expand-shown` | `sessions/<sid>/recall-seen.json` (`SeenSet`) |
| `MS/recall-learning.json` | weights, offsets, days, pending; unversioned | `recall-stats.json` (`RecallStats`); folded into `entries.weight`, `last_access` by Consolidate |
| `MS/recall.idx` | binary, unregistered | kept; registered as `memory-recall-index` |
| `MS/embeddings.db` | bbolt | kept read-only (already imported once) |
| `memory/knowledge/feedback-candidates.md` | jsonl block in Markdown | table `candidates` |
| `HS/hooks/telemetry-*.jsonl` | `telemetryLine`, unversioned, unregistered | `hooktelemetry.Run` schema 2, registered |
| `HS/notices/failures/failures.jsonl` | `Failure`, key `v`, unix seconds | schema 2 under key `schema`, RFC3339, registered |
| asks, claims, notices | schema 1, unix seconds | schema 2, RFC3339 (`Migrate` step per format) |
| `MS/watch-<sid>.log`, `MS/<kind>-<stamp>.log` | free text | unchanged |
| `*.lock` files | lock | move beside their data file; none added, none removed |

---

## Phases

No implementation phase is written. This file is the Context + Decisions stop (template: Approval stop 1); `## Tasks`
follows after the owner answers D1–D12. The gate any later phase will run:

```bash
set -o pipefail
rtk go build ./internal/memory/... ./internal/hooks/... ./internal/platform/settings/... && go vet ./internal/memory/... ./internal/hooks/...
```

### Phase 0 — Capture the baseline (no commit)

Nothing to capture yet: the catalog has no runnable surface. When tasks are written, Phase 0 records `claude-code
memory review`, `memory shadow --conflicts`, `memory search --id <a stored id>`, a `hook PreToolUse --all` replay per
agent from payload files, and row counts per table of a copy of `state/memory.db`.

## Risks

- **Risk: the v10 table rebuild changes exported bytes.** Caught by `shadowMismatches` (render vs imported bytes) run
  on a copy of the db before and after; any path listed is a failure.
- **Risk: two existing 8-hex markers in different docs share a value.** Uniqueness is checked today only across
  loaded bank docs (`batchEnv`, `ops.go:996`). The migration counts duplicates before adding `UNIQUE(id)`; a duplicate
  stops the migration with both paths named, and the owner picks which keeps the value (it is not re-minted silently,
  because the marker is in the Markdown).
- **Risk: moving session files into `sessions/<sid>/` strands a live session's state.** Caught by reading old names
  for one release and by the session-start sweep (`session_start.go:297-326`), which must list both layouts.
- **Risk: lenient typed decode differs from `Nested` for some payload.** Caught by replaying one day of recorded
  payload shapes through both decoders and diffing the merged `Result` (control: a payload with `tool_input` as a
  string must set `Invalid` in both).
- **Risk: typed JSON parsing on the prompt path is slower than the line files it replaces.** Caught by `hook report`
  p95 for `memory-recall` and `memory-update` before and after (R22).
- **Risk: fusion ranking returns different top items than today's keyword ranking.** Caught by the existing recall
  eval (`recallPicksSeen` over a held seen set) run on both rankers; D3 stays open until the numbers exist.
- **Unverified.** Row counts in `state/memory.db` (the read-only open failed in this sandbox), so "no `envelope`
  conflict rows", the number of rows with an empty `id` and the duplicate-marker count are unmeasured. Per-vendor key
  support is read from the normalising code, not from vendor payload captures. Nine `tool_input` keys have no owning
  tool assigned (1.5); the other draft attributes them to harness MCP tools (`msg`, `report`), also unverified. The
  values of `SessionSource`, `CompactTrigger`, `SessionEnd.Reason` and `PermissionMode` are the vendor's; code compares
  only a few of them. Whether Claude Code is the writer of `metadata.originSessionId` is not shown by any harness code.
- research pending: no external prior-art lookup was run for this catalog beyond the survey figures the request
  quoted (graymatter RRF k=60 and decay, gleann phrase-first BM25).

## Decisions

- [ ] D1 — Entry id format
  a) 8 hex for every entry, unique store-wide, mint retries on a clash (0 existing markers rewritten; at about
  20 000 entries roughly 1 mint in 200 000 retries once) b) `e` + 12 hex (no practical clash; every marker in three
  bank files and their archives rewritten, old ids kept as aliases) c) the 32-hex uid (unreadable in prompts, +24
  chars per listing line)
  Today: 8 hex in three files, `z` + 8 hex elsewhere, 32 hex in the db · Recommended: a — no Markdown byte changes
  and old citations stay valid · Blocks: v10 migration, `Op` schema
  Answer: —
- [ ] D2 — Where per-session memory state lives
  a) one folder per session, `sessions/<sid>/`, one typed JSON file per existing writer (same writers, same locks;
  one directory to sweep) b) keep today's file names and change only the content to JSON (smallest move; about 10 700
  files stay in one directory) c) one merged JSON per session (needs one lock over four writers) d) tables in
  `memory.db` (every Stop and prompt hook opens sqlite)
  Today: about 10 700 small text files in `state/harness/memory/` · Recommended: a · Blocks: session types, the
  update gate
  Answer: —
- [ ] D3 — Recall ordering
  a) reciprocal rank fusion (k 60; weights 1.0 / 1.0 / 0.5) after today's admission gates; removes 4 tuning constants
  b) keep keyword-only ordering for hooks and the blend (`0.5 · keyword + cosine` normalised between 0.45 and 0.75)
  for explain c) fusion with no gates (always returns k items, also for unrelated prompts)
  Today: prompt and dispatch recall are keyword-only (`semantic=false`); the blend runs for explain and eval, with
  vectors only when the embedder answers in 150 ms · Recommended: a with `keyword` + `recency` first (no embedder
  call on the prompt path), `vector` added only after the recall eval and a p95 measurement · Blocks: `Recall`
  Answer: —
- [ ] D4 — Decay half-life for the recency rank (`min(weight, exp(-λ · hours))`)
  a) 30 days (λ = 0.00096 / h; matches `hotWindowDays` 30) b) 7 days (favours the current task; a month-old decision
  ranks near last on recency) c) no decay, recency by `updated_at` only
  Today: an access boost of 0.1 per recalled day, capped at 5; nothing decays · Recommended: a; decay only reorders,
  it never closes or archives an entry · Blocks: `Recall`
  Answer: —
- [ ] D5 — Note frontmatter layout
  a) keep `metadata:` nesting, typed keys inside it (0 of 149 notes rewritten; compatible with the vendor's writer)
  b) flat top-level keys (149 notes rewritten; the vendor's writer keeps producing the nested form)
  Today: nested, unvalidated · Recommended: a · Blocks: `NoteMeta`
  Answer: —
- [ ] D6 — Drop conflict kind `envelope` and the peer columns
  a) drop in v10 after the migration verifies zero such rows (else it stops and reports) b) keep them unused
  Today: sync was removed in v8 (`dropSyncV8`); the kind is still the column default · Recommended: a · Blocks: v10
  Answer: —
- [ ] D7 — `index.md`
  a) stop writing it; import its hand-written pointers once as `cites` links and descriptions, keep the file in git
  history (removes the append-only refresh protocol in `bank_region.go`) b) keep it as is
  Today: append-only, owner edits kept, beside a generated `catalog.md` · Recommended: a, only with the owner's yes
  because `rules/persistent-memory.md` states the append-only contract · Blocks: nothing else
  Answer: —
- [ ] D8 — Keyword search engine
  a) keep the custom `recall.idx` segments, register them, add phrase-first ordering there b) move to `entries_fts`
  with `bm25(entries_fts, 3.0, 1.0, 0.5)` and a phrase query (deletes about 28 KB of index code; per-prompt latency
  unmeasured)
  Today: a without phrase ordering; `entries_fts` serves one query · Recommended: a now, b only after a p95
  measurement (R22) · Blocks: nothing else
  Answer: —
- [ ] D9 — Home of the shared status words (`JobStatus`, `OpenState`)
  a) a small `internal/platform/status` package imported by memory, hooks, worktree and A4's packages b) each package
  declares its own copy
  Today: six spellings · Recommended: a, with the words `pending`, `active`, `completed`, `failed`, `stopped` from the
  parent plan §2 and the result kept in a second field (`JobOutcome`). The other draft proposes `queued`, `running`,
  `ok`, `noop`, `failed`, `cancelled` (keeps `ok`, which update, dream, telemetry and dispatch records already use, at
  the price of `noop` being an outcome inside a lifecycle enum). Settle with the A4 catalog · Blocks: every status field
  Answer: —
- [ ] D10 — Link syntax in note bodies
  a) Markdown links only, store-relative, `#<EntryID>` fragment for an entry (render in editors and on GitHub; a
  folder move needs the repoint the index already does) b) add `[[note-name]]` and `[[id:xxxxxxxx]]` (survive folder
  moves; need a new parser and do not render as links)
  Today: Markdown links; no wikilink parser · Recommended: a · Blocks: `links` import
  Answer: —
- [ ] D11 — Session id in hook telemetry
  a) the full `session.ID` (rows join to `session.json`; about 28 more bytes on a 138-byte row, so the 16 MiB day
  file holds about 17 % fewer rows) b) keep the 8-character cut
  Today: b (`telemetrySidLen`) · Recommended: a · Blocks: `hooktelemetry.Run`
  Answer: —
- [ ] D12 — Home of the memory types
  a) a leaf package `internal/memory/memtype` (ids, enums, records; hooks import it without linking the store)
  b) keep them in `internal/memory`
  Today: b; `internal/hooks/memhook` imports all of `internal/memory` · Recommended: a, once the id and enum types
  exist: it is the reuse the owner asked for, and it costs one new package · Blocks: where every type in 1.1–1.4 is
  declared
  Answer: —

**Approval stop 1:** Context and Decisions above. Tasks are written after D1–D12 are answered.

## Differences from the Opus draft

The other draft (background job `20261204T074943.626-claude`, Opus on Databricks, finished `done` after 15m56s) is
`memory/reports/2026-12-04-research-20261204T074943.626-claude.md`. Its claims were checked against the code at the
snapshot; it was folded in as follows.

**Adopted from it (this file changed).**

| Point | Check | Change here |
| --- | --- | --- |
| 8-hex `EntryID` for every entry, `uid` kept internal | `mint` retries on a clash (`ops.go:402`); a wider id rewrites every marker | D1 recommendation reversed from 12 hex to 8 hex; DDL, examples and mapping follow |
| Per-session state as one folder of typed files, the handoff claim kept as a rename | `handoffDoneMarker` (`verbs.go:163`), `watchClaimPath` (`update_gate.go:547`): both are claim files | the single `SessionState` document is replaced by `sessions/<sid>/` (1.4, section 2) |
| No sqlite on the prompt path | `recall.go` and `bank_segment.go` reach the db only through `vectorStore().Head` on the semantic path (`recall.go:350`), which prompt recall does not take | the proposed `access` table is dropped; `AccessEvent` JSONL + `RecallStats` instead |
| `Decision` has three values; rewrites and notes are effects | `tagOf` derives `rewrite` from the fields already (`dispatch.go:148-165`) | `rewrite` removed from `Decision`; `Effect` added |
| `launch` surface; `safety-edit`, `safety-claude-edit` groups | `settings/launch.go:56-57`, `hookspec.go:131-137` | `Surface` gains `launch`; `Applies` replaces four mechanisms; Target shape rows added |
| `held` never set; `refused` is an allow that rewrites | `leaves_receipt.go:67`, `:399`; no other writer | mapping rows corrected (this file had `refused` → `block`) |
| Local-offset timestamps | `hooktelemetry/write.go:169`, `update.go:144` | Target shape and mapping rows added |
| `deleted` entry state; `conflict` op outcome; typed `OpReason` | `shadow/export.go:535` vs `store.go:300`; `ops.go:396` | enums extended |
| `SessionRecord` with `dispatch`, the session → orchestration link | `proc.DispatchIDEnv` is its named source (not opened here) | type and DAG edge 13 added |
| Monthly `jobs-<yyyymm>.jsonl`; `HandoffKind`; `GateOutcome`; `SearchBank`; `Uses []Boundary`; the two older frontmatter dialects; `FailureID` format | each read in the cited file | added |

**Disagreements (this file keeps its position).**

| Point | The other draft | Here | Reason |
| --- | --- | --- | --- |
| Compare-and-set token | `EntryRev` string `<id>@<version>` | `Rev` int beside `id` | the id is already in the op; a composed string is parsed back into the two fields it was built from |
| Provenance | columns `origin_kind`, `origin_job`, `origin_session` on `entries` | `from` rows in `links` | one mechanism for provenance, code scope and supersession; recall scopes with one join |
| Code and orchestration links | `LinkKind` covers notes, entries, files, plans, URLs | `LinkRef` adds `pkg`, `file`, `sym`, `run`, `order`, `stage`, `dispatch`, `task`, `commit` | the request asks how an entry links to run/order/stage/dispatch and package/file/symbol; the other draft has no kind for most of them |
| Link syntax | `[[name]]`, `[[id:…]]` | Markdown links (D10) | no parser exists; they do not render; the index already repoints on a move |
| Job status words | `queued`, `running`, `ok`, `noop`, `failed`, `cancelled` | `pending`, `active`, `completed`, `failed`, `stopped` + `JobOutcome` (D9) | the parent plan §2 already fixes the stage words; `noop` is a result, not a lifecycle state |
| Bank file frontmatter | generated `schema`, `harness_kind: bank`, `target` | none | `rules/persistent-memory.md`: "Typed files have no frontmatter"; the files load into prompts verbatim |
| Reports and techdebt | "generated only" | authored (reports), owner-held in part (techdebt) | reports are prose a leaf writes; `techdebt/tests.md` stays the owner's (same rule file) |
| `embeddings.db` | delete after one release | keep | `importLegacyVectors`: "the file is kept, never deleted" (`shadow/vectors.go:98`) |
| `ToolInput` | sealed interface, one struct per tool, handlers registered with generics | one struct with optional fields | `UpdatedInput` is composed per key across modules (`composeInput`, `bash-timeout` sets only `timeout`); a per-tool sealed type needs a merge function per tool |
| Decay | half-life per entry type (7 d to 365 d, feedback never) | one half-life (D4) | seven numbers with no measurement behind them; start with one and split when the eval shows a type needs it |
| Fusion weights | equal weights, multiplied by the learned weight | 1.0 / 1.0 / 0.5 with the learned weight as the decay ceiling | the figures the owner quoted; one place for `weight` |
| `DocKind`/`Grammar` values | `docs.grammar` has three values | it has six in the db today (`note`, `record`, `file` for whole-file docs, `shadow.go:689-700`) | read in code; this file folds them to `whole` |
| Deny word | `deny` | `block` | on `Stop` the value means "keep going"; `block` is the existing constant and exit-code name |
| `conflicts.kind` | keeps `envelope` | drops it after a zero-row check (D6) | its writer was removed in v8 |
| Job kinds | `catchup`, `refresh` | `update`, `dream`, `embed`, `index`; `catchup` is a trigger | `queueKinds` lists `update`, `dream`; `Spawns.Catchup`/`Refresh` count spawns, not queue kinds (`queue.go:32`, `:460`) |

**Claims in the other draft that did not check out.**

| Claim | Finding |
| --- | --- |
| `claims` is registered at `sessions.go:720` | it is registered, but at `internal/hooks/wthook/claims.go:35`; `sessions.go:720` registers `notices` |
| Triggers `TriggerReimport`, `TriggerAndReupdate` exist (it marks them unverified) | no such identifier in non-test code under `internal/` (`git grep`) |
| `PreCompact.Instructions` (it marks the key unverified) | no handler reads such a key |
| `updatedToolOutput` renders only for Claude | `claudeDoc` has no agent check on that branch, and codex uses `claudeDoc` (`output.go:56`, `:170`); the field comment says Claude only. Left as a check for implementation |

Not in the other draft and kept here: SQL DDL, the `vectors` re-key (the table has no reader or writer today), the
`candidates` table, decisions D6–D8, the per-key vendor column for hook input.

## Tasks

Not written before approval stop 1 (see Decisions).

- [ ] Phase 0.1 — Capture the baseline — leaf: claude, Agent: in-context — owns: state/harness/schema-memory-hooks

## 7. Missing details for the empty-directory rebuild (audit 2026-12-04)

- **Reconcile with updated rulings (`2026-12-04-rulings.md`):**
  1. **Greenfield v1 DDL, not v9→v10 migration:** the rebuilt harness starts from an empty directory and does not
     migrate existing state by default. The SQL DDL in §1.3 becomes `user_version = 1` in the new tree (dropping
     legacy `conflict_archive`, `embeddings.db`, `entry_alias` `z`-ref backfill and old `meta` keys from the fresh
     schema); importing an existing `/Users/edotau/.claude/state/memory.db` is an explicit one-shot `memory import`
     command, not an automatic migration.
  2. **Native `memory/` layout + `[[wikilinks]]` + no splitting by length:** owner rulings (2026-12-04) adopt
     `memory/` in Claude Code's native memory layout (`MEMORY.md` + one file per note with frontmatter), allow
     `[[name]]` links alongside Markdown links, and forbid splitting notes by line length. Decision D10 and the
     "Rejected: wikilinks" line above are superseded by [2026-12-04-memory-codegraph-brain.md](2026-12-04-memory-codegraph-brain.md).
  3. **Hook-automated upkeep:** session-start index injection, prompt/brief recall, post-run reflection/writing,
     `MEMORY.md` index regen, graph re-indexing, broken-code-citation reporting, and periodic prune/distil are all
     driven by hooks or hook-spawned jobs, with the same verbs available manually.
- **Slim hook binary (`cmd/harness-hook` → `bin/.hookd`) and latency contract:**
  - Today `Makefile` builds `cmd/harness-hook` separately under `HOOK_BIN_MAX = 27 MiB` so hooks never link `cli`,
    TUI or heavy vendor SDKs. In the rebuilt tree, `cmd/harness-hook` imports `internal/hook` (rank 10) and only
    explicitly wired hook modules (no blank imports), enforcing a size budget and a p95 latency check (`hook report`,
    R22).
- **Multi-module execution order and composition contract:**
  - Inside one event invocation (`hook.RunID`), modules run in deterministic registry order (own-process gates first
    if `Process: own`, then shared modules in group order).
  - **Decision merge:** `allow < ask < block` (strictest wins).
  - **`UpdatedInput` merge:** key-by-key composition (`composeInput`); later modules see the already-rewritten input
    for read-only inspection (e.g. `guidance-path` sees the command) while conflicting writes to the same key keep the
    first writer and log a telemetry note.
  - **`Context` merge:** concatenated in deterministic module order with `\n\n` separators, capped by event budget.
  - **Failure / budget isolation:** each module runs under `Spec.Budget` minus a 50 ms serialization margin; a panic or
    overrun records `Health: panic | overrun` in telemetry and fails open (`allow`) so a broken hook never hangs an
    agent turn (R40).
