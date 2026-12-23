---
scope: harness
---

# Codegraph Reference (`claude-code graph`)

Every verb, the match tiers, surfaces and the memory map. What an agent needs day to day is the rule:
[rules/memory-graph.md](../../rules/memory-graph.md).

The codegraph indexes the repository into SQLite (`<state>/graph/<repo-hash>/<checkout-hash>.db`, or in-memory
outside git), enforces downward layering via [internal/assets/layers.toml](../../internal/assets/layers.toml),
regenerates the structure map in `docs/reference/layers.md`, syncs per-repo architecture notes into
`memory/codegraph/<repo>.md` (`internal/tools/codegraph`), and serves 12 read-only MCP tools.

`graph check`, `stats` and `view` keep each Go file's scan facts in `<checkout-hash>.db.imports`. An entry is reused only
while the file's size, mtime and ctime are unchanged, and is not stored for a file changed within 2 s of the scan. A new
binary, Go version, module path or build context discards the file, and deleting it costs one full scan.

Incremental sync compares file size, modification time and inode change time on macOS and Linux. Restoring a
file's modification time after a same-size edit still triggers content hashing and reindexing. Platforms without
change timestamps verify content on each sync. Existing databases gain the change-time column through schema
reconciliation; their first sync verifies old stamps. Read errors leave existing indexed facts intact.

## Commands

| Verb | Purpose |
| --- | --- |
| `graph sync [--full\|--syntax-only\|--no-history]` | Incremental sync (hash-stamped; `api_hash`-narrowed typed pass) |
| `graph stats [--langs]` | Snapshot counts, typed/fallback/stale packages, languages |
| `graph symbol <name\|id>... [--kind]` | Find symbols with file and line range |
| `graph slice [<target>...] [--grep <pat> [-F]] [--callers] [--max-lines]` | Extract enclosing declaration bodies (Go/Python/TS/MD) + caller spans |
| `graph callers\|callees <sym>... [--depth] [--min-tier]` | Call graph (`--side-effects` filters stdlib I/O) |
| `graph implementers <iface\|type>...` | Local interface/type satisfaction (`implements`) |
| `graph dependents\|dependencies <target>... [--depth]` | Package/file import and Markdown reference graph |
| `graph impact <target>... \| --diff <rev> [--depth]` | Blast radius (structural, semantic, 1-hop co-change), then surfaces |
| `graph cycles [--level package\|dir\|layer\|symbol]` | Cycle detection |
| `graph check [--rules <file\|->] [--waived] [--exit-code]` | Report layer, shape, blank-import, and Go quality findings |
| `graph pkgs [path]... [--format text\|json\|edges]` | Local package import edges (`go list` parity) |
| `graph view [--level layer\|dir\|package\|level] [--format]` | Roll-up view (`text`, `json`, `mermaid`, `dot`) |
| `graph split [path]... [--by layer\|level\|dir]` | Disjoint wave-ordered work parts (`intra_wave_edges: 0`) |
| `graph overlaps --tasks <file\|->` | Indirect overlaps across task ownership lists |
| `graph chunks [path]... [--target-lines]` | Dependency-ordered declaration spans |
| `graph readme [--write\|--check [--exit-code]]` | Regenerate the structure map in `docs/reference/layers.md`, or report its drift |
| `graph query` | Typed JSON `Query` on stdin -> `Result` on stdout |
| `graph serve --mcp` | Stdio MCP server exposing 12 read-only tools |

## Persistent MCP slice reuse

The harness `graph_slice` tool reuses direct file/range/file-symbol results across processes when `no_callers: true`
is explicit. For example:

```json
{"target":"internal/tools/ctxstore/search.go#Search","no_callers":true}
```

Default caller-aware requests, symbol-name discovery, and grep discovery always call the graph service. An added
file can change those results even when every previously returned file is unchanged. The cache does not suppress
text or change the result schema.

Cache identity includes the canonical checkout root, state directory, build stamp, every slice option, hashes of
requested source files and layer rules, and the graph database/WAL size and mtime generation. Source hashing catches
same-size edits with restored mtimes. A second fingerprint after extraction prevents saving results across a
concurrent dependency change. Requests with absolute or symlinked file targets, more than 32 files, files over
2 MiB, unresolved targets, or results larger than 256 KiB use the ordinary service without persistent reuse.

Cache files use the existing `<state dir>/graph/slices/` path: 256 replaceable slots of at most 256 KiB each and a
24-hour validity window. Hash collisions evict a slot; the full key must match before reuse. Memory holds at most
128 entries with a 30-second validity window. Writes are atomic and optional; corrupt, expired, missing, or
unwritable cache files fall back to extraction. Results matching the scrubber are not written to disk. Returned
slices and snapshot language maps are copied before callers can mutate them.

The cache accelerates repeated extraction, not initial discovery: cold writes add hashing, serialization, and
persistence work. TTLs are checked on access; expired disk slots may remain until replaced but cannot exceed the
fixed slot budget. The generation stamp assumes normal SQLite writes; manually rewriting a graph DB/WAL while
restoring its size and mtime requires clearing the slice cache.

## Tiers and rules

- Tiers (strongest to weakest): `exact` (`go/types`) > `extracted` (syntax/imports) > `inferred` (interface fan-out,
  co-change) > `ambiguous` (2–5 syntax candidates). Default query `--min-tier` is `inferred`.
- `graph check` and `graph readme --check` are report-only (exit 0 unless `--exit-code`, R40). Every `[[allow]]`
  waiver in `layers.toml` requires a non-empty `reason`; unused waivers are reported as `stale_waiver`.
- MCP (`graph serve --mcp`) fixes `root` to its startup checkout and runs syntax-only sync (`ReadOnlySync: true`),
  never invoking `go/packages`.

## Surfaces

A surface is a consumer the import graph cannot see: a TypeScript mod that parses a verb's JSON, an editor or vendor
config built from provider data. `internal/assets/layers.toml` declares each one as a `[[surface]]` row
(`graph.Surface`):

| Key | Meaning |
| --- | --- |
| `name` | Unique name, printed as `also verify <name>` |
| `when` | Globs of changed paths that reach the surface |
| `verify` | Globs of the files that make up the surface |
| `run` | Commands that check it |
| `why` | The dependency in one line; a row without it is a decode error |

`graph impact <target>...` and `graph impact --diff <rev>` end with one row per surface whose `when` matches a target,
a changed file or the file of a touched symbol; `--format json` carries them as `surfaces`. Rows today: `agent-views`,
`usage-mod`, `databricks-editors`, `databricks-agents`. The list is a report and exits 0 (R40). Add a row in the same
change that adds a consumer of this kind.

## Memory integration (`memory/codegraph/<repo>.md`)

- `claude-code memory graph [--root <dir>]` (`tools/codegraph.RenderRepoMap` + `bank.WriteRepoMap`) writes each
  repository's structure map to `memory/codegraph/<repo>.md` (using `layers.toml` when present, else directory/package
  groups and top import edges) and reindexes `state/memory/memory.db` + `memory/MEMORY.md` (pinned at the top of
  `## <repo>`).
- `hooks/remember` pings the proxy daemon's debounced `/_graph/sync` endpoint in the background on `SessionStart`,
  repo code `Edit|Write`, and `Stop` so `memory/codegraph/<repo>.md` stays fresh without blocking hooks.
- `claude-code memory recall <query> --graph [--root <dir>]` adds live read-only symbol/package matches from the
  codegraph DB alongside memory note hits. `docs/reference/layers.md` remains the checked-in static map for this repo.

## Wave-ordered lanes & comment sweeps

- **Wave-ordered lane pipeline (`lane.CodegraphProgram`):** `claude-code agents worktree run <lane> [<paths>...]
  [--target main] [--clean=true]` executes `split -> create -> execute -> lane-gate -> enqueue
  -> sweep` natively in Go (`internal/dispatch/lane/wave_flow.go`).
- **Graph-scoped comment cleanup (`workflow.DocSweepProgram`):** `claude-code clean --doc-sweep [--dry-run] [subtree...]
  [--diff <range>] [--depth 1] [--tag <TAG>] [--land]`
  expands touched files via `codegraph`, cleans comments with concurrent workers on disjoint files in one collector
  lane (one commit per round), filters stale claims against live symbols, and indexes retained `[TAG]` reports in
  `memory/reports/`. Set `CLAUDE_CODE_DOC_SWEEP=1` (scan) or `auto` (detached lane sweep at `Stop`) to enable
  automatic hook checks in `hooks/quality`.
