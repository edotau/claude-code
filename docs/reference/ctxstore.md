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
  `exec:<lang>-<ms>`, `exec:run_script-<lang>-<rand>`, `exec:goroutines-<rand>-<key>`, `batch:<ms>`, `spill:bash-<ms>`.
  Pass that path in `paths` to search one output; an output path is matched in every worktree, so the pointer works
  from any directory.
- A path in `paths` that is not on disk is read as a source path, so a missing file gives no hits and no error.
- Content is split by format before indexing: Go declarations (AST), brace and indent languages, Markdown sections,
  JSON/YAML/TOML, JSONL, diffs, and logs with their stack traces kept on the entry.
- Text passes `redact.Scrubber` (patterns) before it is stored. The hook spills the output it has already masked.
- `ctxstore` holds no HTTP client: a caller that indexes URLs passes `Options.FetchURL` (the CLI and the MCP server
  pass `web.Fetch`). The hook passes none, so `.hookd` does not link `net/http`.

## Retention

`Store.Prune` runs at the start of `Search`, `Execute` and `Batch`; the hook's spill never prunes.

| Setting | Default | Effect |
| --- | --- | --- |
| `maxIndexedFileAgeDays` | 30 | file sources not read for this long are removed |
| `maxCommandOutputAgeDays` | 14 | output sources and journal rows older than this are removed |
| `maxDatabaseSizeMB` | 250 | over this size, the 64 least recently read sources are removed per call |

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
oversized Bash output (over 80 lines or 6144 bytes), writes the full masked text as a `spill:bash-<ms>` source within
120 ms, and appends `full output indexed at <path>` to the note. An output whose spill cannot be written is passed
on whole. `remember` lists a session's five most recent sources under `## Spilled (ctxstore on <host>)` in its
compaction handoff; a first or latest prompt cut at 400 runes is stored whole (scrubbed) as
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
