---
scope: global
---

# ctxstore Reference: Off-Context Index and Search

Where large output goes instead of the model's context, and how it is found again. The short form is the rule:
[rules/tools.md](../../rules/tools.md).

## Surfaces

| Surface | Entry | Tools |
| --- | --- | --- |
| CLI | `claude-code ctx <search\|exec\|batch\|stats\|resume\|purge>` (also `claude-code agents ctx --<mode>`) | all six |
| MCP | `harness` server (`claude-code agents codemode --mcp`, `internal/dispatch/codemode/ctx.go`) | `ctx_search`, `ctx_execute`, `ctx_batch` |
| Script bridge | `codemode.ctx_search`, `codemode.ctx_batch` inside `run_script` (`/ctx/search`, `/ctx/batch`) | search, batch |
| Pi mod | `mods/codemode/index.ts` | `ctx_search`, `ctx_batch` |
| Hook | `mask` on `PostToolUse` (`internal/hooks/mask/compact.go`) | writes spills only |

Request and result types are `memo.Ctx*` (`internal/core/memo/spill.go`, `CtxSchema`); the store is
`internal/tools/ctxstore`.

## Store

- One SQLite file, `<state dir>/ctxstore/context.db` (`--db` or `CONTEXT_MODE_DB_PATH` overrides it), with two FTS5
  indexes over one copy of the text: Porter stemming and trigrams. A query runs on both and the ranks are fused
  (reciprocal rank fusion).
- A source is one file, URL, or command output, keyed by worktree and path. Output sources carry a generated path:
  `exec:<lang>-<ms>`, `exec:<content address>`, `batch:<ms>`, `spill:bash-<ms>`.
  Pass that path in `paths` to search one output; an output path is matched in every worktree, so the pointer works
  from any directory.
- A path in `paths` that is not on disk is read as a source path, so a missing file gives no hits and no error.
- Content is split by format before indexing: Go declarations (AST), brace and indent languages, Markdown sections,
  JSON/YAML/TOML, JSONL, diffs, and logs with their stack traces kept on the entry.
- Text passes `redact.Scrubber` (patterns) before it is stored. The hook spills the output it has already masked.
- `ctxstore` holds no HTTP client: a caller that indexes URLs passes `Options.FetchURL` (the CLI and the MCP server
  pass `web.Fetch`). The hook passes none, so `.hookd` does not link `net/http`.

## Persistent references and opt-in deltas

`run_script` and `run_goroutines` spills use `Store.IndexReference`. It hashes the scrubbed output together with
its worktree, session, kind, and label. Repeating the same output reuses its source and chunks, including after
reopening the database. Changed output gets another address, leaving the previous output retrievable until normal
retention removes it. Repeated previews still contain text. `Store.Index` preserves the caller's path and its
existing replacement behavior; references are an explicit API choice.

The MCP and Pi-native `ctx_search` tools and script bridge accept `delta: true`; CLI callers use `ctx search --delta`:

```json
{"queries":["needle"],"paths":["exec:<content address>"],"delta":true}
```

The first delta search returns ordinary snippets. An identical later delta search in the same identified session
replaces an unchanged snippet with `[unchanged <fingerprint>; delta=false for text]` when that saves bytes. Changed
and new hits retain their text; missing hits disappear. Omit `delta`, or pass `delta: false`, to recover the ordinary
snippets with unchanged ranking and pagination. Deltas compare the full chunk, snippet, source identity, line
bounds, and title; a changed portion outside the current snippet also invalidates its reference. Baselines include
the query, root, scope, agent, pagination, direction, depth, and snippet cap. A new session starts with full text.
Without an explicit session ID or recognized session environment variable, delta requests return full text.
Pi IPC carries the active dispatch identity per tool request and applies it only to the fallback child environment;
an unidentified Pi turn uses full snippets rather than borrowing a daemon's session for delta references.

Schema 2 adds `delta_pages` to the existing SQLite database without rebuilding sources or FTS indexes. It holds
at most 128 baselines of at most 16 KiB each, expires with output retention, and is cleared by the corresponding
session/worktree/all purge. Eviction or an absent baseline falls back to full snippets. Ordinary search events
record the estimated bytes before and after delta reduction; baseline rows do not inflate call statistics.

Writable opens upgrade older schemas without deleting sources. A binary refuses to rewrite a newer schema it
does not understand. `doctor ctxstore` suggests `claude-code ctx stats` for an upgrade, not a purge. Restart older
long-lived MCP processes after installing a schema change so every agent uses the current implementation.

JIT file and directory scans hash the current scrubbed contents even when size and mtime match. Unchanged files
keep their chunks; changed files replace them, and deleted or binary-converted files do not return old text.
Directory `maxScanBytes` now covers all candidate bytes validated in each call, including an unchanged warm scan.
Use narrower paths when the selected directory exceeds that budget. Searches without `paths` continue searching
the stored snapshot and do not refresh arbitrary disk files. Directory depth and ignore rules still bound discovery;
a path-filtered search can include previously indexed descendants outside the current discovery depth.

## Retention

`Store.Prune` runs at the start of `Search`, `Execute` and `Batch`; the hook's spill never prunes.

| Setting | Default | Effect |
| --- | --- | --- |
| `maxIndexedFileAgeDays` | 30 | file sources not read for this long are removed |
| `maxCommandOutputAgeDays` | 14 | output sources and journal rows older than this are removed |
| `maxDatabaseSizeMB` | 250 | over this live-page size, the 64 least recently read sources are removed per call |

Reusable SQLite freelist pages do not count as live data. The physical database file can remain larger after
deletions, especially for older databases without incremental vacuum; that alone must not evict fresh context.
Reported database size still includes the physical database, WAL and shared-memory files.

`claude-code ctx purge --scope session|worktree|all` removes sources by hand.

## Configuration

Later entries win: built-in defaults, `<state dir>/ctxstore/config.json`, `<repo root>/.agents/context-mode.json`,
then `CONTEXT_MODE_*` environment keys (`internal/tools/ctxstore/config.go`).

| File key | Environment key | Default |
| --- | --- | --- |
| `maxOutputPreviewBytes` | `CONTEXT_MODE_MAX_OUTPUT_BYTES` | 4096 |
| `maxAutoIndexBytes` | `CONTEXT_MODE_MAX_AUTO_INDEX_BYTES` | 524288 |
| `maxScanBytes` | `CONTEXT_MODE_MAX_SCAN_BYTES` | 4194304 |
| `defaultScanDepth` | `CONTEXT_MODE_DEFAULT_SCAN_DEPTH` | 2 |
| `maxSubdirScanDepth` | `CONTEXT_MODE_MAX_SUBDIR_SCAN_DEPTH` | 5 |
| `maxDatabaseSizeMB` | `CONTEXT_MODE_MAX_DATABASE_SIZE_MB` | 250 |
| `skipDotDirectories` | `CONTEXT_MODE_SKIP_DOT_DIRECTORIES` | true |
| `respectGitignore` | `CONTEXT_MODE_RESPECT_GITIGNORE` | true |
| `defaultSearchScope` | `CONTEXT_MODE_DEFAULT_SEARCH_SCOPE` | `worktree` |
| `ignoredDirs` | none | `.git`, `node_modules`, `vendor`, `dist`, ... |

## Hook spill

With the `output_compact` reducer on (`claude-code review reducers on --features output_compact`), `mask` trims an
Bash output over 16 KiB to head, diagnostics and tail (a smaller one over 80 lines or 6144 bytes loses only
passing-test lines; `--max-bytes` sets both limits), writes the full masked text as a `spill:bash-<ms>` source within
120 ms, and appends `full output indexed at <path>` to the note. An output whose spill cannot be written is passed on
whole. `remember` lists a session's five most recent sources under `## Spilled (ctxstore on <host>)` in its compaction
handoff; a first or latest prompt cut at 400 runes is stored whole (scrubbed) as
`spill:handoff-<id8>-<first|latest>-<ms>` within 120 ms and the cut line ends in `(full: ctx_search:<path>)`.

The shell rule table (`shellwrap.Decide`, [rules/tools.md → Shell output](../../rules/tools.md#shell-output-rtk))
decides how much may be cut (`cutModeFor`):

| Command | Cut |
| --- | --- |
| a keep rule holds it raw (`rg`, `grep`, `git grep`, machine-readable flags, `rtk bypass`) | none |
| `go test`, held raw by rule | `=== RUN`, `=== PAUSE`, `=== CONT` and `--- PASS:` lines only |
| anything else, `rtk`-wrapped lines included | those lines, then first 30, last 25 and up to 25 diagnostic lines |

## Health

`claude-code doctor` runs the `ctxstore` check: an in-memory FTS5 probe, then a read-only open of `context.db`
(schema version, both indexes, source and chunk counts, size).

## Reuse measurements (2026-12-16)

Measured on macOS/arm64, Apple M5 Max. Medians of three runs of 100 iterations per case:

```sh
go test ./internal/tools/ctxstore ./internal/dispatch/codemode -run '^$' \
  -bench 'Benchmark(ContextReference|ContextDelta|SliceReuse)$' -benchtime=100x -count=3 -benchmem
```

| Equivalent workload | Uncached/full | Cold reference/cache | Warm disk/reference | Warm memory |
| --- | --- | --- | --- | --- |
| Index the same 8,600-byte output | 591 µs | 388 µs | 30.3 µs | n/a |
| Extract the same direct file-symbol slice | 275 µs | 536 µs | 89.8 µs | 58.9 µs |

The index baseline replaces the same source and chunks; the reference cases retain an identical source address and
reuse chunks. Cold reference samples remove the fixture source outside the timed interval. The graph modes share
one root, query and source; all return the same 591-byte JSON result. Cold samples clear both cache layers outside
the timed interval; disk samples clear only memory. Warm graph reuse is about 3.1× from disk or 4.7× from memory
against the uncached service; the cold cache path costs about 1.9× as much. Repeated output indexing is about 19.5×
faster when its existing reference can be reused. These are small fixed fixtures, not whole-repository speedups.

The identical context search returns 2,012 JSON bytes in full mode and 382 in warm delta mode (81% fewer bytes).
Its median latency increases from 230 µs to 305 µs: delta retrieval saves response bytes and still runs the search,
hashes the results, and stores the baseline. This is not a search-computation speedup or a measured token ratio.

A separate-process stdio MCP check used the built binary and this repository's actual `Search` declaration. The
first `graph_slice` call took 5.91 ms and the second process took 0.87 ms, with identical 298-byte rendered output
and unchanged cache-file mtime. Initialization and process launch were outside these call timings. Separate-process
`ctx_search` calls against `search.go` returned 3,085 / 469 / 3,059 rendered bytes for cold full / delta / recovered
full; first-call indexing telemetry accounts for the 26-byte full-response difference. Recovered hit objects were
identical. An absent query returned zero hits. These live timings are individual observations, not distributions.

The race-tested negative controls cover same-size/restored-mtime source edits, rule edits, added grep files and
symbols, deletions, binary conversion, root/scope/options isolation, immutable returned results, expiration,
oversized results, bounded concurrent baselines, schema-1 upgrade, purge, cancellation, and full text recovery.
