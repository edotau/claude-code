# Plan: Codegraph, the first feature of the rebuilt harness, and the directory structure it draws

Suggested slug: codegraph-first-feature

Date: 2026-12-04. Snapshot: `02d5d63c4` (today's code is reference only; line numbers are from this snapshot).

Status: design, not yet approved. The first feature to build. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.
Paths under "today" are relative to `/Users/edotau/.claude/`. Paths under "new" are relative to the new, empty
directory.

## Context

**Goal.** Design the codegraph tool for the rebuilt harness, the directory structure it checks, and the README
diagram it regenerates. Planning only; no code is written here.

**Rulings that bind this design (main plan, "Rulings on scope").** Empty directory, nothing ported. No test file,
test function, fixture or test helper until the whole feature is finished; verification is build, vet and live
checks. Only `AGENTS.md`, `CLAUDE.md`, a `Makefile` and system prompts come over, each through an edit pass.
README with the approved structure first, codegraph second. Third-party libraries for APIs and protocols; helpers on
the standard library. R40: a layering check reports and never blocks unless the owner decides otherwise (D3).

**What the new tool must fix (found this session).**

| Shortcoming today | Evidence | Fix in this design |
| --- | --- | --- |
| Default view cannot show layers: 11 partitions, 58 of 72 possible edges between the 9 downstream ones | `claude-code plan partition internal cmd --viz mermaid` (section 1.4) | Views are by layer, by package and by topological level; waves are levels, which have no edge inside a wave by construction (section 4.8) |
| No package-level edge list | Had to use `go list` (140 packages, 1305 internal import edges, counted 2026-12-04) | `graph pkgs` prints it; it must equal `go list` (build step 2) |
| Nothing checks a layering rule | No rule type in `internal/dev/codegraph/` | `layers.toml` plus `graph check` (sections 4.6, 6) |
| Upward imports found by hand (114, 47 into one UI package) | Session count | `Violation{kind: upward}` grouped by target package |
| Go only | `extractors: []Extractor{GoExtractor{}}` (`internal/dev/codegraph/store.go:122`) | `Lang` enum and one extractor per language (section 4.2, build step 8) |
| Not a typed tool for agents | Only `plan partition` on the shell | One `Query` type behind the CLI and an MCP server (section 7) |
| Edges are file → package only; no calls | `Edge{DstPkg, Kind, Label, Weight}` (`extract_go.go:42-47`) | Symbol nodes and `calls`, `implements`, `references` edges with a confidence tier |
| One database per checkout path, never pruned | `state/harness/codegraph/`: 97 files, about 480 MB (`ls` block total 984504) | One folder per repository, a lane's database seeded from its base, stale ones removed at sync (section 5) |
| Partition label names a directory the partition does not own | Partition `internal/assets` lists `internal/agent/*.go` first (section 1.4); `clusterLabel` picks the directory with most files (`partition.go:724-739`) | A part's `Root` is the common directory of its packages, else its first package |

**Approaches.**

- DECISION: one index (SQLite) with typed nodes and edges, three independent consumers over it: layer check,
  queries, partition. The layer check and README renderer need only import edges, so they are built first and work
  without the database (build step 1).
- DECISION: types live in `internal/core/graph` (no logic), the implementation in `internal/tools/codegraph`, so
  `flow`, `hooks` and `memory` use the types and a `Querier` interface without importing the implementation.
- DECISION: Go is resolved with `go/types` through `golang.org/x/tools/go/packages`; a call that cannot be resolved
  is dropped and counted, never guessed (the gleann idea named in the brief; its repository was not re-read this
  session, so the tier names are taken from the brief).
- Rejected: keep today's shape (file → package edges, affinity clustering). It cannot answer callers or show layers.
- Rejected: adopt `go-arch-lint` or `depguard` for the layer rule. Both check import direction only, are Go only,
  and cannot draw the README tree or feed partitioning; the rule file here borrows go-arch-lint's idea of naming a
  component once (section 6).
- Rejected: an LSP client (`gopls`) as the resolver. It needs a running server per checkout and gives no bulk edge
  export.
- Left out on purpose: struct-field nodes, control-flow edges, the HTML viewer (`render.go` `renderHTML`), embedding
  vectors over symbols, cross-repository graphs.

## 1. Inventory as found

### 1.1 Types today

| Type | Fields | Where |
| --- | --- | --- |
| `Extractor` (interface) | `Supports(rel) bool`, `Extract(ctx, abs, rel, module) (FileFacts, error)` | `internal/dev/codegraph/extract_go.go:18-21` |
| `FileFacts` | `Path`, `Pkg`, `MtimeNs`, `Size`, `Symbols`, `Edges` | `extract_go.go:24-31` |
| `Symbol` | `Name`, `Kind` (`func`, `type`, `const`, `var`), `Exported`, `Line` | `extract_go.go:34-39`, `100-138` |
| `Edge` | `DstPkg`, `Kind`, `Label`, `Weight` | `extract_go.go:42-47` |
| Edge kinds | `import` (weight 3), `test_import` (1), `symbol_ref` (0.5), `side_effect` (calls into `os`, `os/exec`, `net/http`, `net`, `database/sql`, `syscall`, `io/ioutil`) | `store.go:30-36`, `extract_go.go:50-53`, `176-199`, `243-264` |
| `Graph` | `root`, `dbPath`, `module`, `db`, `extractors`, `truncated` | `store.go:42-49` |
| `SyncOpts`, `SyncStats` | `SkipCochange`, `MaxFiles`; `TotalFiles`, `ParsedFiles`, `DeletedFiles`, `CochangeUpdated`, `Truncated` | `store.go:52-64` |
| `PartitionOpts` | `MinParts` 3, `MaxParts` 5, `MaxPackages` 15, `HubThreshold`, `IsolateHubs` | `partition.go:15-21`, `167-178` |
| `Part`, `PartEdge`, `CutResult` | part: `root`, `files`, `packages`, `intra_edges`, `wave`, `hub`, `callers`; edge: `from`, `to`, `count`, `hub` | `partition.go:24-51` |
| `Impact` | `path`, `dir`, `depth`, `reason` (`imports`, `cochange`), `via` | `partition.go:54-60` |
| `TaskOwns`, `IndirectOverlap` | `ID`, `Owns`; `from_task`, `to_task`, `reason`, `files` | `partition.go:63-74` |
| `VizNode`, `VizEdge`, `VizGraph` | render input; formats `mermaid`, `dot`, `html` | `render.go:12-66` |
| `plans.PartitionResult` | `mode`, `counts`, `large`, `phases`, `plan_review`, `phase_rows`, `chunks`, `waves`, `partitions`, `strategy`, `subtree_index`, `graph` | `internal/dev/plans/partition.go:100-115` |
| `plans.WorkPartition`, `GraphMetrics`, `Strategy` | `root`, `file_count`, `owns`, `intra_edges`, `wave`, `hub`, `callers`; coupling counts; `class`, `mode`, `partitions`, `workers`, `worktrees`, `waves` | `plans/partition.go:77-97`, `269-276` |
| `plans.PlanPartition` | `tasks`, `lanes`, `collectors`, `levels`, `waves`, `critical_path`, `blockers`, `held`, `hot`, `indirect_overlaps` | `plans/partition_plan.go:22-37` |
| `pack.PartitionPlan`, `Partition`, `CodeChunk`, `FileSpan`, `FileMetadata`, `ImportRef`, `SymbolRef` | chunk: `id`, `order`, `lines`, `oversize`, `spans`, `files`; symbol ref has `receiver`, `start_line`, `end_line` (the graph's `Symbol` has neither) | `internal/agent/pack/partition.go:21-82` |

Constants: direct limit 5 files, 3–5 parts, depth 3, 15 packages per part, codex plan review at 4 packages
(`plans/partition.go:25-32`); swarm 3–5 workers (`:279-282`); chunk target 1,500 lines (`pack/partition.go:18`);
co-change over the last 200 commits, commits over 30 files skipped, pairs seen twice or more kept, 5 s limit
(`cochange.go:15-21`); sync cap 20,000 files (`store.go:28`).

### 1.2 Storage today

SQLite through `internal/platform/sqlite` (`modernc.org/sqlite v1.63.0`, `go.mod:19`), one file per canonical
checkout path: `state/harness/codegraph/<sha256(path)[:16]>.db` (`store.go:67-71`); a non-git root is indexed in
memory (`plans/partition.go:252-256`). Tables (`store.go:136-170`): `meta(key, value)` with keys `module` and
`cochange_head`; `files(path PK, pkg, mtime_ns, size)`; `symbols(file, name, kind, exported, line)`;
`edges(src_file, dst_pkg, kind, label, weight)`; `cochange(file_a, file_b, count)`.

Incremental rule: list with `git ls-files -z --cached --others --exclude-standard` (`store.go:567`); a file is
re-parsed when its `(mtime_ns, size)` differs (`store.go:303-307`); a changed module path re-parses everything
(`store.go:234`, `262-268`); an unparseable file keeps its path row and loses its facts without an error
(`store.go:338`); co-change is rebuilt whole when `HEAD` differs from `cochange_head` (`cochange.go:36`, `121`).
Nothing is derived into tables: partitions, blast radius and overlaps are computed per call.

### 1.3 Verbs, flags and callers today

There is no `graph` verb. The graph is reached only through `claude-code plan partition` (`internal/cli/plan.go:179-229`):

| Flag | Meaning | Line |
| --- | --- | --- |
| `<path>...` | repo-relative scope | `plan.go:181` |
| `--plan <file>` | lanes, collectors, waves and wave-1 dispatch for a plan | `:184` |
| `--run`, `--agent`, `--read-only`, `--contract`, `--target-filename` | dispatch one leaf per partition | `:186-190` |
| `--chunks`, `--emit-dir` | declaration-safe chunks; write `plan.json`, manifests, `ask.jsonl`, `waves.jsonl` | `:191-192` |
| `--by-dir` | directory depth instead of the graph | `:193` |
| `--group-indirect` | with `--plan`: merge indirectly overlapping tasks into one lane | `:194` |
| `--viz mermaid\|dot\|html` | render; excludes `--format json`, route and dispatch flags | `:195`, `:218-225` |
| `--format json` | `PartitionResult` | `:183` |

Callers of `internal/dev/codegraph` (five non-test files, `git grep -l "dev/codegraph"`):

| Caller | Uses | Where |
| --- | --- | --- |
| `plans.Partition` | `Open` / `OpenMemory`, `SyncWith`, `Partition`, `SubtreeContracts` | `internal/dev/plans/partition.go:118-310` |
| `plans.PartitionPlanWith` | `IndirectOverlaps(tasks, 1)`, then wave ordering or lane merge; `RenderViz` | `internal/dev/plans/partition_plan.go:99-125`, `587-609` |
| `cli` | `ErrRuntime`, `ValidateVizFormat`, `IndirectOverlap` printing | `internal/cli/plan.go:224`, `267`; `plan_partition.go:341` |
| direct-or-lane note | `DBPath`, `Open`, `IndirectOverlaps`; a missing database finds nothing | `internal/hooks/wthook/route.go:191-259` |
| `pack.ChunkPlan` (indirect, through `plans`) | re-parses files itself for spans; does not read the graph | `internal/agent/pack/partition.go:93-113` |
| `waves.FinishPartition` | prints or dispatches a `PartitionResult` | `internal/agent/waves/partition.go:126-190` |
| `agents dispatch --partition-plan [--emit-dir]` | a second entry to `pack.ChunkPlan`; writes `plan.json`, `chunks-p*.json`, `ask.jsonl`, `waves.jsonl` | `internal/agent/ask/flags.go:182-183`, `ask/partition.go:67` |
| review loop context | `plans.Partition(` | `internal/dev/review/loop/reviewcontext.go` |

Details confirmed from the Astra draft after checking the code: the chunker parses Go a second time with
`go/parser` and cuts only Go at declarations, other files are whole (`internal/agent/pack/chunk.go:147-149`); its
`sha256` field holds the first 16 bytes of the hash (`chunk.go:137`); the direct-or-lane note never syncs the graph
and has a 1.5 s budget and a one-minute cache (`route.go:32`, `:34`, `:232-238`); its message says "through
importers" although `IndirectOverlaps` also follows co-change (`partition.go:899-907`); the Mermaid renderer drops
every hub edge when any non-hub edge exists (`render.go:78-82`), so the picture in 1.4 shows no arrow into wave 1.

Documents that describe it: section 10.

### 1.4 Output shape observed (2026-12-04)

`claude-code plan partition internal cmd --format json`: `mode: "swarm"`, `counts: {files: 1950, directories: 172,
packages: 142}`, `large: true`, `phases: ["1","2","4","6","7","8","9","10"]`, `plan_review: "codex"`, eight
`phase_rows` objects (`id`, `name`, `agent`, `output`, `gate`), `chunks: 11`, `waves: 3`, then `partitions[]` each
with `root`, `file_count` and a full `owns` file list. The first partition is labelled `internal/assets`, has
`file_count: 516`, and its `owns` begins with `internal/agent/accept.go`; test files are in `owns`. The first 4,000
bytes do not reach the end of the first `owns` list.

`--viz mermaid`: a `flowchart LR` with `Wave 1 — Foundation Hubs` (`1.1 internal/assets`, 41 dirs, 516 files, 460
intra; `1.2 internal/platform/parallel`, 1 dir, 2 files) and `Wave 2 — Downstream` with nine nodes of 13–15 dirs
each (`internal/agent/ask`, `internal/assets/memory`, `internal/cli`, `internal/cli/menu`, `internal/dev/doctor`,
`internal/dev/worktree`, `internal/hooks/safety`, `internal/bank`, `internal/proxy/server`). Edges are numbered
import counts in both directions between most pairs (`2.3 → 2.4` 26 and `2.4 → 2.3` 23, for example), so no order
can be read from it.

## 2. Proposed directory structure

Imports go only from a higher rank to a lower rank. Two directories of the same rank do not import each other
(`within = "isolated"`); packages inside one directory do. `[x]` = exists after the first feature.

Revisions to the layering proposed at the start of the session, each from catalog evidence:

| Starting point | Revision | Reason |
| --- | --- | --- |
| `provider, proxy` one rank | `provider` (3) below `proxy` (4) | The proxy adds upstream auth from provider credentials (main plan A3 "Proxy") |
| `tool, memory, driver` one rank | `tool`, `memory` (5) below `driver` (6) | Each driver renders vendor files through `vendorcfg` and `capability` (access catalog T38, 1.6) |
| `flow, hooks` one rank | `flow` (8) below `hooks` (9) | Hook handlers call plan-task claims and the land queue (main plan A2 "Hook ↔ memory / orchestration") |
| `assets` unplaced | rank 0 beside `platform` | Embedded data imports only `embed` |
| codegraph types unplaced | `core/graph` | The orchestration `Edge{kind: indirect}` and memory `LinkRef` kinds `pkg`, `file`, `sym` need the types, not the indexer |

```text
.                                  rank  layer     holds
├── README.md                 [x]  —     —         overview + generated structure section (section 3)
├── AGENTS.md  CLAUDE.md      [x]  —     —         brought over through the edit pass
├── Makefile                  [x]  —     —         build, vet, install, structure (edit pass)
├── layers.toml               [x]  —     —         the layer rule a person writes (section 6)
├── go.mod  go.sum            [x]  —     —         module github.com/edotau/claude-code
├── cmd/
│   └── claude-code/          [x]  12    main      func main only; calls internal/cli
├── internal/
│   ├── platform/                       0     platform       helpers; standard library only; no internal imports
│   │   ├── fsx/              [x]                  atomic write, canonical path, tree walk
│   │   ├── proc/             [x]                  run a child process; git with NUL-separated output
│   │   └── textx/                                 width, wrapping, hashing helpers (when a second user exists)
│   ├── assets/                    0     platform       embedded data: provider and capability defaults, templates
│   ├── core/                      1     core      types and interfaces only; standard library only
│   │   ├── graph/            [x]                  node, edge, tier, layer, violation, split, chunk, query types
│   │   ├── ids/                                   RunID, OrderKey, StageKey, DispatchID, Trace
│   │   ├── status/                                one status vocabulary per kind; severity
│   │   ├── route/                                 Resolved, Target
│   │   ├── capability/                            Capability, Kind, Access (types only)
│   │   ├── event/                                 one struct per hook event
│   │   └── memo/                                  EntryID, LinkRef
│   ├── store/                     2     store     persistence primitives
│   │   ├── sqlite/           [x]                  open, pragmas, migrate by user_version
│   │   ├── vault/                                 sealed secrets, env, overlays
│   │   └── statefile/                             versioned JSON and JSONL records, schema registry
│   ├── observe/                   2     store     logs, hook telemetry, usage, failures
│   ├── provider/                  3     provider  registry, auth, credentials, served models, inventory
│   ├── proxy/                     4     proxy     loopback server, wire translation, leases, session tokens
│   ├── tools/                     5     tools     what an agent may use
│   │   ├── codegraph/        [x]                  index, sync, queries, split, chunks
│   │   │   ├── extract/      [x]                  one extractor per language; no database import
│   │   │   ├── layers/       [x]                  rule file, check, tree and Mermaid rendering; no database import
│   │   │   └── serve/        [x]                  MCP server over the query type (last step of the feature)
│   │   ├── toolset/                               the capability list: Load, Set.For
│   │   ├── vendorcfg/                             Config, codecs, format transcode
│   │   └── rtk/  web/                             shell-output wrapper; web search and fetch
│   ├── bank/                      5     tools     note store, ops, recall, export
│   ├── driver/                    6     driver    one directory per agent CLI: claude, codex, copilot, gemini, opencode, pi
│   ├── dispatch/                  7     dispatch  one dispatch: env, record, hand-back, budget, contract
│   ├── flow/                      8     flow      orders, stages, plans, lanes, land, review
│   ├── hooks/                     9     hooks     event handlers
│   ├── ops/                       10    ops       install, configure, doctor, sync, instruction index
│   └── cli/                  [x]  11    cli       verb dispatch and flag parsing; first verb is graph
├── agents/  rules/  skills/  commands/  —   —     system prompts (Markdown), each through the edit pass
├── docs/                          —     —         templates, reference
└── state/                         —     —         untracked: vault, memory, graph databases
```

After the first feature the Go tree is 9 packages: `cmd/claude-code`, `internal/cli`, `internal/platform/fsx`,
`internal/platform/proc`, `internal/core/graph`, `internal/store/sqlite`, `internal/tools/codegraph`,
`internal/tools/codegraph/extract`, `internal/tools/codegraph/layers`, plus `internal/tools/codegraph/serve` when
step 9 lands. The network catalog (nice to have) is not placed; when it becomes active its directory is added to
`layers.toml` in the same commit, otherwise `graph check` reports it as `unassigned`.

```mermaid
flowchart TB
  main["12 main<br/>cmd/claude-code ✔"] --> cli["11 cli<br/>internal/cli ✔"]
  cli --> ops["10 ops<br/>internal/ops"]
  ops --> hooks["9 hooks<br/>internal/hooks"]
  hooks --> flow["8 flow<br/>internal/flow"]
  flow --> dispatch["7 dispatch<br/>internal/dispatch"]
  dispatch --> driver["6 driver<br/>internal/driver"]
  driver --> L5
  subgraph L5["5 tools"]
    tool["internal/tools<br/>codegraph ✔ · toolset · vendorcfg · rtk · web"]
    bank["internal/bank"]
  end
  L5 --> proxy["4 proxy<br/>internal/proxy"]
  proxy --> provider["3 provider<br/>internal/provider"]
  provider --> L2
  subgraph L2["2 store"]
    store["internal/store<br/>sqlite ✔ · vault · statefile"]
    observe["internal/observe"]
  end
  L2 --> core["1 core<br/>internal/core<br/>graph ✔ · ids · status · route · capability · event · memo"]
  core --> L0
  subgraph L0["0 platform"]
    platform["internal/platform<br/>fsx ✔ · proc ✔ · textx"]
    assets["internal/assets"]
  end
```

An arrow means "may import"; a layer may also import any layer below the one drawn (`reach = "any-lower"`). ✔ marks
what exists after the first feature. The generated version of this diagram adds a count of real import edges on
each arrow and draws a violation as a red dashed arrow.

## 3. README.md outline

| # | Section | Content | Written by |
| --- | --- | --- | --- |
| 1 | Title and one paragraph | What the harness is | hand |
| 2 | Status | Which features exist; the first line says "codegraph only" until the next feature lands | hand |
| 3 | Structure | The tree and the Mermaid diagram of section 2, between markers | generated |
| 4 | Layer rules | One sentence per rule and a pointer to `layers.toml` | hand |
| 5 | Build and run | `make build`, `make vet`, `make structure`, `claude-code graph -h` | hand |
| 6 | Verification | No tests until a feature is finished; the live checks of the current feature | hand |
| 7 | What was brought over | `AGENTS.md`, `CLAUDE.md`, `Makefile`, prompts; each with its edit-pass date | hand |

**Markers.** The structure section sits between two HTML comments:

```text
<!-- graph:structure:begin rules=<sha256(layers.toml)[:12]> tree=<sha256(sorted built package dirs)[:12]> -->
...tree block, then mermaid block...
<!-- graph:structure:end -->
```

**Regenerated by** `claude-code graph readme --write` (`make structure`). Input: `layers.toml` for the approved
directories, ranks and one-line descriptions (`about`, and `[layer.dir]` rows for sub-directories); the working tree
for which directories hold Go files (`[x]`) and for the real import-edge counts. Output order is the rule file's
order, so two runs on the same tree give the same bytes.

**Stale detection.** `claude-code graph readme --check` renders in memory and compares with the text between the
markers. It prints what differs in three groups: `added` (a directory with code that the README does not show),
`removed` (shown as built, no code on disk), `changed` (rank, description or edge count). Exit status 0 when equal,
1 when different; nothing calls it automatically (D3). The two hashes in the begin marker make the cheap case a
string compare. `graph check` separately reports a code directory that no layer claims (`unassigned`), which is the
case where the README cannot be regenerated truthfully until `layers.toml` is edited.

**Before any code (build item 1).** The first commit holds `README.md` with the structure section written by hand
in the generator's format, and `layers.toml` as its machine-readable twin (D8). The first `graph readme --write`
(build step 1) replaces the hand-written block; the resulting diff is the proof that the two agree.

## 4. Type catalog (`internal/core/graph`, standard library only)

JSON names are the lower-case field names with underscores. "Req" = always set.

### 4.1 Identifiers

| Type | Go type | Format | Example |
| --- | --- | --- | --- |
| `NodeID` | `string` | `<prefix>:<value>`; prefixes below | — |
| module | | `mod:<module path>` | `mod:github.com/edotau/claude-code` |
| package, local | | `pkg:<directory relative to the repo root>` | `pkg:internal/tools/codegraph` |
| package, not local | | `ext:<import path>` | `ext:os/exec`, `ext:golang.org/x/tools/go/packages` |
| file | | `file:<repo-relative path>` | `file:internal/cli/graph.go` |
| symbol | | `sym:<package dir>.<Name>` or `sym:<package dir>.<Receiver>.<Method>` | `sym:internal/core/graph.Edge`, `sym:internal/tools/codegraph.Index.Sync` |
| `LayerName` | `string` | lower-case word from `layers.toml` | `core` |
| `PartID` | `string` | `w<wave>.<n>`, both from 1 | `w2.3` |
| `ChunkID` | `string` | `<PartID>.c<order>` | `w2.3.c1` |
| `SplitID` | `string` | 12 hex of sha256 over the split key, parts and owns | `9f2c41aa07be` |

`pkg:`, `file:` and `sym:` ids are byte-equal to the memory catalog's `LinkRef` of the same kind, so a memory link
resolves with one lookup. Symbol id rules: a pointer receiver is written without `*`; type parameters are omitted;
each `init` is `init#<file base name>`; `_` declarations get no node; a function literal has no node and its calls
belong to the enclosing declaration; an external test package (`foo_test`) maps to the same `pkg:` node with
`is_test` set on its files, symbols and edges.

### 4.2 Enums

| Enum | Value | Meaning |
| --- | --- | --- |
| `NodeKind` | `module` | one `go.mod` (or one `package.json`, `pyproject.toml`) |
| | `package` | a directory of source in one language, or a package outside the repository |
| | `file` | one tracked or untracked-unignored file |
| | `symbol` | one top-level declaration or method |
| `Origin` (packages) | `local` | inside the repository |
| | `std` | the language's standard library |
| | `external` | a third-party dependency |
| `Lang` | `go`, `typescript`, `python`, `shell`, `markdown` | extractor that produced the node; `markdown` covers prompt files |
| `SymbolKind` | `func` | function |
| | `method` | function with a receiver |
| | `type` | named type that is not an interface |
| | `interface` | named interface type |
| | `const`, `var` | package-level constant, variable |
| | `heading` | Markdown heading (prompt files only) |
| `EdgeKind` | `declares` | containment: module → package, package → file, file → symbol, type → its method |
| | `imports` | file → package (as written); the package → package view is the roll-up |
| | `calls` | symbol → symbol; or symbol → `ext:` package with `via` naming the function, for calls that leave the repository |
| | `implements` | type symbol → interface symbol (method set satisfies it) |
| | `references` | symbol → symbol use that is not a call (type use, value read, function value, embedding); Markdown file → file, package or symbol it names |
| | `co_change` | file — file, changed in the same commits; stored once with the smaller id first |
| `Tier` | `exact` | resolved by the type checker (`go/types`) |
| | `extracted` | read from syntax with exactly one possible target (an import-qualified name, a unique package-level name, an import line) |
| | `inferred` | not written in the source; derived by a stated rule: interface-method call fanned out to each implementer's method, `co_change` from history |
| | `ambiguous` | syntax-only call with 2–5 candidates; one edge per candidate. Above 5, or 0, the call is dropped and counted in `Snapshot.dropped_calls` |
| `Within` | `isolated` | directories of one layer do not import each other (default) |
| | `free` | they may |
| `Reach` | `any-lower` | may import every lower rank (default) |
| | `next-lower` | only the rank directly below |
| `External` | `any` | third-party imports allowed (default) |
| | `std` | standard library only |
| `TestsMode` | `same` | test files follow the same rule (default) |
| | `exempt` | edges with `is_test` are not checked |
| `ViolationKind` | `upward` | imports a higher rank |
| | `sideways` | imports another directory of the same rank under `isolated` |
| | `skip` | imports below the next rank under `next-lower` |
| | `external` | third-party import in a `std` layer |
| | `shape` | declares a symbol kind the layer's `declares` list leaves out |
| | `unassigned` | a code directory no layer claims |
| | `cycle` | a cycle among packages (languages that allow it) or among layer directories |
| | `stale_waiver` | an `[[allow]]` row that matches no edge |
| `View` level | `layer`, `dir`, `package`, `level` | grouping of the roll-up; `level` = longest import path below a package |
| `Basis` (of a `Hit`) | `structural` | reached through `imports` or package membership |
| | `semantic` | reached through `calls`, `references` or `implements` |
| | `historical` | reached through `co_change`; one hop only, never continued through another edge |
| `SplitBy` | `layer` | a wave per rank (default when `layers.toml` exists) |
| | `level` | a wave per topological level (default otherwise) |
| | `dir` | directory depth only; no graph (today's `--by-dir`) |
| `Op` | `stats`, `symbol`, `callers`, `callees`, `dependents`, `dependencies`, `implementers`, `impact`, `cycles`, `check`, `view`, `split`, `overlaps`, `chunks` | the query a `Query` asks |

Tier order for `min_tier`: `exact` > `extracted` > `inferred` > `ambiguous`. Queries default to `inferred` and above.

### 4.3 Node

One struct; the "Kinds" column says which node kinds fill a field.

| Field | Go type | Kinds | Meaning |
| --- | --- | --- | --- |
| `id` | `NodeID` | all, Req | section 4.1 |
| `kind` | `NodeKind` | all, Req | |
| `name` | `string` | all, Req | module path, package name, base name, symbol name |
| `lang` | `Lang` | all but module | |
| `origin` | `Origin` | package | |
| `import_path` | `string` | package | as an import statement writes it |
| `layer` | `LayerName` | package, file, symbol | derived from the rule file at query time; empty when unassigned |
| `typed` | `bool` | package | edges of its files are tier `exact` |
| `pkg` | `NodeID` | file, symbol | owning package |
| `file` | `string` | symbol | repo-relative path |
| `path` | `string` | file | repo-relative path |
| `lines` | `int` | file | line count |
| `generated` | `bool` | file | has a `Code generated ... DO NOT EDIT.` line |
| `fqn` | `string` | symbol | `<import path>.<Name>` or `<import path>.<Recv>.<Name>` |
| `sym_kind` | `SymbolKind` | symbol | |
| `recv` | `string` | symbol (`method`) | receiver type name |
| `exported` | `bool` | symbol | |
| `line`, `end_line` | `int` | symbol | 1-based, inclusive |
| `sig` | `string` | symbol | one-line signature from the type checker; empty at tier `extracted` |
| `is_test` | `bool` | file, symbol | in a `_test.go` file (or the language's test naming) |
| `weight` | `int` | package, symbol | derived: number of distinct nodes with an edge into it, test edges excluded |

### 4.4 Edge

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `from`, `to` | `NodeID` | Req | direction per `EdgeKind` |
| `kind` | `EdgeKind` | Req | |
| `tier` | `Tier` | Req | `declares` and `imports` are always `extracted` or `exact` |
| `file` | `string` | Opt | file holding the evidence (empty for `co_change`) |
| `line` | `int` | Opt | first site |
| `count` | `int` | Req | number of sites, or commits for `co_change` |
| `via` | `string` | Opt | the external function for a call that leaves the repository; the interface method for an `inferred` call; `embed` for an embedding reference |
| `is_test` | `bool` | Opt | the evidence is in a test file |

`PkgEdge{from, to NodeID; files, sites int; is_test bool}` is the package → package roll-up of `imports`; it is what
`graph pkgs`, the layer check, cycles and split read.

### 4.5 Snapshot

Carried by every result so a reader knows what the answer covers.

| Field | Go type | Meaning |
| --- | --- | --- |
| `root`, `module` | `string` | checkout and module path |
| `head` | `string` | commit at the last sync; `dirty: bool` beside it |
| `synced_at` | `time.Time` | |
| `files`, `packages`, `symbols`, `edges` | `int` | counts |
| `typed_packages`, `fallback_files` | `int` | packages resolved by the type checker; files that fell back to syntax |
| `stale_packages` | `int` | packages whose files changed since their typed edges were written |
| `context` | `string` | the Go build context of the typed load: `GOOS/GOARCH`, tags (D13) |
| `dropped_calls` | `int` | calls with no or too many candidates |
| `truncated` | `bool` | the file cap was hit (today's `SyncStats.Truncated`) |
| `rules_hash` | `string` | 12 hex of `layers.toml`, empty when absent |
| `langs` | `map[Lang]int` | files per language |

### 4.6 Layer, rules, violation

`Layer`: `name LayerName` (Req) · `rank int` (Req; position in the file, from 0) · `dirs []string` (Req; glob with
`**`) · `about string` (Req; one line, printed in the README tree) · `within Within` · `reach Reach` ·
`external External` · `declares []SymbolKind` (Opt; empty = any) · `sub []DirNote` (`{dir, about string}`, README
lines for sub-directories).

`Rules`: `schema int` (=1) · `module string` · `tests TestsMode` · `ignore []string` (globs never indexed for the
check) · `layers []Layer` · `allow []Waiver` · `hash string` (derived).

`Waiver`: `from string` · `to string` (package directory globs) · `reason string` (Req; a row without one is a
decode error) · `until string` (Opt; a date after which the row is reported, not removed).

`Violation`:

| Field | Go type | Meaning |
| --- | --- | --- |
| `kind` | `ViolationKind` | section 4.2 |
| `from`, `to` | `NodeID` | packages (or the package and the symbol for `shape`) |
| `from_layer`, `to_layer` | `LayerName` | |
| `file`, `line` | `string`, `int` | first import site |
| `sites` | `int` | import statements behind this row |
| `waived` | `bool` | matched an `[[allow]]` row; listed under its own heading and not counted |
| `reason` | `string` | the waiver's reason, or the cycle path for `cycle` |

`CheckReport`: `violations []Violation` · `by_kind map[ViolationKind]int` · `by_target []TargetCount` (`{to NodeID,
sites int}`, descending: the "47 into one package" answer) · `waived int` · `complete bool` (every in-scope file
was listed and parsed) · `clean bool` (true only when `complete` and no unwaived violation; an incomplete scan
never prints "0 violations").

### 4.7 View

`View`: `level` (`layer`, `dir`, `package`, `level`) · `groups []Group` (`{name string, rank int, packages int,
files int, lines int, built bool}`) · `edges []GroupEdge` (`{from, to string, packages int, sites int, violation
ViolationKind}`). `violation` is empty for an allowed edge.

### 4.8 Split, part, overlap

The replacement for `CutResult`, `PartitionResult` and `IndirectOverlap`.

`Split` carries no `direct` / `fanout` / `swarm` word: that is workflow vocabulary and `flow` derives it from
`counts` and `len(parts)` (adopted from the Astra draft; today it is `Strategy.Mode`, `plans/partition.go:271`).
A package is never divided between parts. A dependency that runs through a package outside the scope still orders
two parts (A → unselected B → C gives `C` before `A`).

`Split`: `id SplitID` · `by SplitBy` · `counts {files, directories, packages int}` ·
`parts []Part` · `waves int` · `intra_wave_edges int` (0 unless `--max-waves` merged levels) · `hubs []NodeID`
(packages whose `weight` is at or above the hub threshold; information only) · `notes []string`.

`Part`: `id PartID` · `wave int` · `layer LayerName` · `root string` (common directory of its packages, else the
first package) · `packages []NodeID` · `owns []string` (disjoint across parts) · `files`, `lines int` ·
`depends_on []PartID` (earlier waves only) · `callers []NodeID` (packages outside the scope that import it) ·
`tests []string` (test files, listed apart from `owns`).

How waves are cut: over the package import graph restricted to the scope, a package's level is the longest path to
a package with no in-scope imports. Two packages of one level never import each other, so a wave has no internal
edge; that is the property today's affinity clustering lacks. With `by: layer` a wave is a rank and any same-rank
edge (allowed under `free`) orders two parts inside the wave through `depends_on`. Inside a wave, packages are packed
into at most `max_parts` parts by shared directory prefix, then by `co_change` weight. `--max-waves N` merges
adjacent levels and reports the edges that then fall inside a wave.

`TaskOwns`: `id string` · `owns []string` (paths or globs). `Overlap`: `from_task`, `to_task string` ·
`reason EdgeKind` (`imports`, `calls`, `co_change`) · `tier Tier` · `evidence []string` (files or symbols). An
`Overlap` becomes the orchestration catalog's `Edge{from, to, kind: indirect, source: computed, evidence}`.

### 4.9 Chunk

`Chunk`: `id ChunkID` · `part PartID` · `order int` (reading order: a package's dependencies before it, inside a
package declarations in file order) · `lines int` · `oversize bool` (one declaration over the target) ·
`spans []Span` (`{path string, start_line, end_line int}`) · `files []FileMeta` (`{path, lang, hash string,
imports []string, symbols []NodeID}`). Spans come from `line` and `end_line` of symbol nodes, so the chunker no
longer parses files a second time (today `pack` re-parses, section 1.3).

### 4.10 Query and result

One request type for the CLI, the MCP server and Go callers.

`Query`:

| Field | Go type | Used by | Meaning |
| --- | --- | --- | --- |
| `op` | `Op` | all, Req | |
| `root` | `string` | all | checkout; default the working directory's checkout |
| `targets` | `[]string` | all but `stats`, `check`, `cycles` | each a `NodeID`, a repo-relative path or glob, an import path, or a bare symbol name; resolved by `Resolve` |
| `diff` | `string` | `impact` | a git revision range; its changed files and symbols become the targets |
| `depth` | `int` | neighbour ops, `impact`, `overlaps` | hops; default 1, `impact` 2; 0 = unbounded |
| `kinds` | `[]EdgeKind` | neighbour ops, `impact` | default per op |
| `min_tier` | `Tier` | ops over `calls` and `references` | default `inferred` |
| `tests` | `bool` | all | include `is_test` nodes and edges; default false |
| `level` | `string` | `view`, `cycles` | `layer`, `dir`, `package`, `level`; `cycles` also `symbol` |
| `rules` | `string` | `check`, `view`, `split` | rule file path; `-` = standard input; default `layers.toml` at the root |
| `by`, `max_parts`, `max_packages`, `max_waves` | `SplitBy`, `int` ×3 | `split` | defaults `layer` or `level`, 5, 15, 0 |
| `tasks` | `[]TaskOwns` | `overlaps` | |
| `target_lines` | `int` | `chunks` | default 1500 |
| `limit` | `int` | all | rows returned; default 200; `Result.more` says how many were cut |
| `sync` | `string` | all | `auto` (default: sync if stale), `skip`, `full` |

`Result`: `schema int` (=1) · `op Op` · `snapshot Snapshot` · `nodes []Node` · `edges []Edge` · `hits []Hit` ·
`pkg_edges []PkgEdge` · `cycles [][]NodeID` · `check *CheckReport` · `view *View` · `split *Split` ·
`overlaps []Overlap` · `chunks []Chunk` · `unresolved []string` (targets that matched nothing, each with up to 3
nearest ids) · `more int` · `notes []string`.

`Hit` (neighbour ops and `impact`): `node Node` · `depth int` · `via EdgeKind` · `basis Basis` · `from NodeID`
(the node it was reached from) · `tier Tier` (the weakest tier on the path) · `site string` (`file:line`).

`sync: auto` means two things by caller. On the shell it runs the whole incremental sync. From the MCP server and
from a hook it runs steps 1–3 only (hash check and syntax pass, which write nothing but the tool's database) and
never starts the Go type load; packages whose typed edges are older than their files are counted in
`Snapshot.stale_packages` (adopted from the Astra draft's point that a type load starts the Go toolchain and writes
its caches, so it does not belong behind a read-only tool).

Interfaces: `Querier { Query(ctx, Query) (Result, error) }` and `Resolver { Resolve(ctx, root, ref string) (Node,
bool) }`. `flow`, `hooks` and `memory` take these; `cli` or `ops` passes the `codegraph` implementation in.

## 5. Storage

**SQLite**, through `internal/store/sqlite` over `modernc.org/sqlite` (D2 gives the numbers against one JSON file).
Path: `<state>/graph/<sha256(git common dir)[:16]>/<sha256(checkout path)[:16]>.db`; a root outside git is indexed
in memory, as today. Two rules replace today's unbounded folder: when a checkout has no database and its repository
folder holds another, the newest is copied first (content hashes then make nearly every file "unchanged"); every
sync removes databases in that folder whose checkout path no longer exists.

Schema (`PRAGMA user_version = 1`):

```sql
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
-- keys: module, head, cochange_head, extractor (version string), toolchain (go version), gomod_hash, synced_at

CREATE TABLE nodes(
  id        INTEGER PRIMARY KEY,
  key       TEXT NOT NULL UNIQUE,          -- the NodeID
  kind      TEXT NOT NULL,                 -- module | package | file | symbol
  name      TEXT NOT NULL,
  lang      TEXT NOT NULL DEFAULT '',
  pkg       INTEGER REFERENCES nodes(id),  -- file, symbol
  file      INTEGER REFERENCES nodes(id),  -- symbol
  origin    TEXT NOT NULL DEFAULT '',      -- package: local | std | external
  path      TEXT NOT NULL DEFAULT '',      -- file path, package dir or import path
  sym_kind  TEXT NOT NULL DEFAULT '',
  recv      TEXT NOT NULL DEFAULT '',
  exported  INTEGER NOT NULL DEFAULT 0,
  line      INTEGER NOT NULL DEFAULT 0,
  end_line  INTEGER NOT NULL DEFAULT 0,
  sig       TEXT NOT NULL DEFAULT '',
  is_test   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX nodes_pkg  ON nodes(pkg, kind);
CREATE INDEX nodes_name ON nodes(name) WHERE kind = 'symbol';

CREATE TABLE files(                        -- sync stamps; one row per file node
  node      INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  size      INTEGER NOT NULL,
  mtime_ns  INTEGER NOT NULL,
  hash      TEXT NOT NULL,                 -- sha256 of the content
  lines     INTEGER NOT NULL,
  generated INTEGER NOT NULL DEFAULT 0,
  state     TEXT NOT NULL                  -- exact | extracted | unparsed
);

CREATE TABLE packages(                     -- sync stamps; one row per local package node
  node        INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  src_hash    TEXT NOT NULL,               -- hash over its files' hashes
  api_hash    TEXT NOT NULL,               -- hash over exported symbols' fqn + sig
  typed       INTEGER NOT NULL,
  type_errors INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE edges(
  src     INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  dst     INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  kind    TEXT NOT NULL,
  tier    TEXT NOT NULL,
  owner   INTEGER REFERENCES nodes(id) ON DELETE CASCADE,  -- file whose text is the evidence; NULL for co_change
  line    INTEGER NOT NULL DEFAULT 0,
  count   INTEGER NOT NULL DEFAULT 1,
  via     TEXT NOT NULL DEFAULT '',
  is_test INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX edges_dst   ON edges(dst, kind);
CREATE INDEX edges_src   ON edges(src, kind);
CREATE INDEX edges_owner ON edges(owner);
```

**Stored:** nodes, the edges an extractor or the history scan produced, sync stamps. **Derived at query time, never
stored:** `layer` of a node, violations, the package roll-up (`PkgEdge`), levels, cycles, weight, split, overlaps,
chunks, views. They depend on the rule file or the scope, both of which change without a file changing.

**Incremental update rule** (one `Sync`):

1. List files with `git ls-files -z --cached --others --exclude-standard`; outside git, walk and skip dot
   directories, `vendor` and `node_modules` (today's rule, `store.go:612-614`). The cap stays at 20,000 files and
   sets `truncated`.
2. A file whose `(size, mtime_ns)` equals its stamp is unchanged. Otherwise hash it: an equal hash updates the stamp
   only; a different hash marks the file changed. Rows of files no longer listed are deleted (cascade removes their
   symbols and owned edges).
3. Syntax pass over changed files, in parallel: replace the file's symbol nodes, its `declares` and `imports` edges,
   and its syntax-tier `calls` and `references` edges, in one transaction with step 2.
4. A package is dirty when a file in it changed, appeared or disappeared. After step 5 recomputes a dirty package's
   `api_hash`, every local package that imports it becomes dirty if the hash changed; repeat until no hash changes.
   A change inside a function body therefore re-resolves one package.
5. Typed pass (Go): `packages.Load` on the dirty package directories with `NeedName | NeedFiles | NeedSyntax |
   NeedTypes | NeedTypesInfo | NeedImports`; dependencies come from export data, so only dirty packages are checked
   from source. Per file: when the file has no type error, its syntax-tier `calls` and `references` are replaced by
   `exact` ones from `types.Info.Uses` and `Selections`, and `sig` is filled; when it has one, the file keeps its
   syntax-tier edges and its `files.state` is `extracted`. A call through an interface method stores one `exact`
   edge to the interface method and one `inferred` edge per implementer's method.
6. `implements`: recomputed for (types of dirty packages × all local interfaces) and (interfaces of dirty packages ×
   all local types) with `types.Implements` on the value and pointer method sets. Standard-library interfaces are
   left out (D7).
7. `co_change`: when `HEAD` differs from `meta.cochange_head`, delete and rebuild from the last 200 non-merge
   commits (today's constants, section 1.1).
8. Full rebuild when `meta.extractor`, `meta.toolchain`, `meta.gomod_hash` or `meta.module` differs, or on
   `--full`.

Without a `go` toolchain on `PATH` or without `go.mod`, steps 5–6 are skipped and `Snapshot.typed_packages` is 0
with a note; every query still answers at tier `extracted`.

**Concurrency, empty repos and git edge cases.**

- **SQLite pragmas & locking (`store/sqlite`):** open every graph database with `PRAGMA journal_mode=WAL`,
  `PRAGMA synchronous=NORMAL`, `PRAGMA foreign_keys=ON`, and `PRAGMA busy_timeout=5000`. Two concurrent `graph sync`
  processes serialize on SQLite's write lock (`BEGIN IMMEDIATE`) rather than corrupting or dropping rows; MCP
  (`graph serve --mcp`) and hook callers open read-only when `--sync skip` and never hold write transactions past the
  hash/syntax pass.
- **Zero-commit repos & shallow clones:** on day 1 of the empty-directory rebuild, `HEAD` does not exist yet.
  `git rev-parse --verify HEAD` failing sets `Snapshot.head = ""` and skips step 7 (`co_change`) without error.
  Step 7 runs `git log -M --no-merges --name-only -n 200` so renamed files map to current paths rather than leaving
  orphan pairs, and degrades cleanly on shallow clones with fewer than 200 commits.
- **Side-effect queries:** today's graph stores 3,405 `side_effect` edges (`os`, `os/exec`, `net`, `net/http`,
  `database/sql`, `syscall`). Because the new model stores external calls as `calls` edges to `ext:` packages, no
  separate `side_effect` edge kind is needed; `graph callees --side-effects` (and `Query.side_effects: true`) filters
  `calls` to that stdlib I/O set so EGM scout `side_effects[]` and security audits keep exact parity.

## 6. The layer rule file

**File:** `layers.toml` at the repository root. **Format: TOML.** Reasons: a person writes it and each exception
needs a written reason, so comments are required (rules out JSON); `[[layer]]` is an ordered list, and the order is
the rank, so no rank numbers exist to keep in sync (go-arch-lint's adjacency list needs every pair written out; 11
layers with "any lower" would be 55 entries); no meaning hangs on indentation; `BurntSushi/toml` is already chosen
as a direct dependency by the main plan and reports unknown keys (`MetaData.Undecoded`), which the loader turns
into a named-key error. YAML would also work and is the stage-block format in skills (D4).

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `schema` | int | — (Req) | 1 |
| `module` | string | from `go.mod` | checked against `go.mod`; a mismatch is reported |
| `tests` | `same` \| `exempt` | `same` | whether test-file imports are checked |
| `ignore` | []glob | `[]` | directories left out of the check and the README |
| `[[layer]]` | ordered list | — (Req) | first = rank 0 (lowest) |
| `layer.name` | string | — (Req) | unique |
| `layer.dirs` | []glob | — (Req) | `**` matches any depth; a package belongs to the first layer that matches |
| `layer.about` | string | — (Req) | one line for the README tree |
| `layer.within` | `isolated` \| `free` | `isolated` | imports between this layer's `dirs` entries |
| `layer.reach` | `any-lower` \| `next-lower` | `any-lower` | how far down it may import |
| `layer.external` | `any` \| `std` | `any` | third-party imports |
| `layer.declares` | []SymbolKind | any | allowed top-level symbol kinds |
| `[[layer.sub]]` | `dir`, `about` | — | README lines for sub-directories; no rule effect |
| `[[allow]]` | `from`, `to`, `reason`, `until` | — | an accepted exception; `reason` required |

Complete example for the structure in section 2:

```toml
schema = 1
module = "github.com/edotau/claude-code"
tests  = "same"
ignore = ["mods/**", "container/**", "plans/**", "state/**"]

# Lowest first (ranks 0-13; matches 2026-12-04-directory-structure.md).
# A layer may import any layer above it in this file, never one below it.

[[layer]]
name     = "platform"
dirs     = ["internal/platform/**", "internal/assets/**"]
about    = "helpers and embedded data; standard library only; no internal imports"
external = "std"
  [[layer.sub]]
  dir = "internal/platform/fsx"
  about = "atomic write, canonical path, tree walk"
  [[layer.sub]]
  dir = "internal/platform/paths"
  about = "config/state/repo paths and single PLANS_DIR/PLAN_DRAFTS_DIR resolver"
  [[layer.sub]]
  dir = "internal/platform/proc"
  about = "run a child process; process groups; git with NUL-separated output"
  [[layer.sub]]
  dir = "internal/assets"
  about = "embedded defaults and templates"

[[layer]]
name     = "core"
dirs     = ["internal/core/**"]
about    = "types and interfaces only"
within   = "free"            # core/route may use core/ids
external = "std"
declares = ["type", "interface", "const", "method"]
  [[layer.sub]]
  dir = "internal/core/graph"
  about = "node, edge, tier, layer, violation, split, chunk, query types"

[[layer]]
name  = "store"
dirs  = ["internal/store/**"]
about = "persistence primitives: sqlite, statefile, vault, ledger"
  [[layer.sub]]
  dir = "internal/store/sqlite"
  about = "open, pragmas, migrate by user_version"

[[layer]]
name  = "observe"
dirs  = ["internal/observe/**"]
about = "measuring, never deciding: telemetry, price, budget, usageimport, audit"

[[layer]]
name  = "provider"
dirs  = ["internal/provider/**"]
about = "registry, auth, credentials, reach, served models, routing pick"

[[layer]]
name  = "proxy"
dirs  = ["internal/proxy/**"]
about = "loopback server, wire translation, tries, team scopes, session tokens"

[[layer]]
name  = "tools"
dirs  = ["internal/tools/*/**", "internal/bank/**"]
about = "what agents and the harness use: codegraph, capability, vendorcfg, shellwrap, skilldoc, instruction, mcp, web; memory"
  [[layer.sub]]
  dir = "internal/tools/codegraph"
  about = "index, sync, queries, split, chunks"
  [[layer.sub]]
  dir = "internal/tools/codegraph/extract"
  about = "one extractor per language"
  [[layer.sub]]
  dir = "internal/tools/codegraph/layers"
  about = "rule file, check, tree and Mermaid rendering"
  [[layer.sub]]
  dir = "internal/tools/codegraph/serve"
  about = "MCP server over the query type"

[[layer]]
name  = "driver"
dirs  = ["internal/driver/*/**"]
about = "unified Driver interface and one directory per agent CLI or server"

[[layer]]
name  = "dispatch"
dirs  = ["internal/dispatch/**"]
about = "one dispatch: env, launch, live socket, takeover, record, hand-back, contract, tree"

[[layer]]
name  = "flow"
dirs  = ["internal/flow/**"]
about = "orders, stages, gates, plans, lanes, merge train, review loop"

[[layer]]
name  = "hooks"
dirs  = ["internal/hooks/**"]
about = "event dispatcher and hook modules"

[[layer]]
name  = "ops"
dirs  = ["internal/ops/**", "internal/net/**"]
about = "install, configure, doctor, usage reports, statusline, editor sync; pairing (nice to have)"

[[layer]]
name  = "cli"
dirs  = ["internal/cli/**"]
about = "verb dispatch, flag parsing, interactive menu and TUI only"

[[layer]]
name  = "main"
dirs  = ["cmd/claude-code/**"]
about = "full CLI func main only"
reach = "next-lower"         # claude-code calls cli and nothing else

[[layer]]
name  = "main-slim"
dirs  = ["cmd/harness-hook/**", "cmd/rtkwrap/**"]
about = "slim standalone binaries that must not link cli or vendor SDKs"
reach = "any-lower"          # each links only its owning layer (hooks, tools/shellwrap/shim)

# No [[allow]] rows: the tree starts with none. A row looks like this:
# [[allow]]
# from   = "internal/bank"
# to     = "internal/tools/codegraph"
# reason = "resolves sym: links until the Resolver interface is injected"
# until  = "2027-01-15"
```

A `dirs` entry of the form `internal/tools/*/**` makes each child directory its own unit for `isolated`, so
`tools/vendorcfg` importing `tools/codegraph` is `sideways` while `codegraph` importing `codegraph/extract` is not.
`internal/core/**` under `within = "free"` treats all of `core` as one unit.

## 7. Command surface and the typed tool

### 7.1 Verbs: `claude-code graph <verb>`

Global flags: `--root <dir>` (default: the checkout of the working directory), `--format text|json` (text is at
most 80 columns), `--sync auto|skip|full`, `--tests`, `--limit N`. Every `--format json` prints one `Result`.

| Verb | Arguments and flags | Prints | `Op` |
| --- | --- | --- | --- |
| `sync` | `--full`, `--syntax-only`, `--no-history` | the `Snapshot` and what changed (files parsed, packages re-typed, databases removed) | — |
| `stats` | | `Snapshot`; `--langs` adds the per-language table | `stats` |
| `symbol` | `<name or id>...` `--kind` | matching symbol nodes with file and lines | `symbol` |
| `callers` | `<symbol>...` `--depth` `--min-tier` | `Hit` rows: who calls it | `callers` |
| `callees` | `<symbol>...` `--depth` `--min-tier` | what it calls, external calls included | `callees` |
| `implementers` | `<interface>...` | types that satisfy it; for a type: interfaces it satisfies | `implementers` |
| `dependents` | `<path or package>...` `--depth` | packages that import it, directly or through others | `dependents` |
| `dependencies` | `<path or package>...` `--depth` `--external` | what it imports | `dependencies` |
| `impact` | `<path, glob or symbol>...` or `--diff <rev range>`; `--depth` (default 2), `--no-history` | blast radius: `Hit` rows by depth with the edge kind that reached each | `impact` |
| `cycles` | `--level package\|dir\|layer\|symbol` | each cycle as a node list; "none" otherwise | `cycles` |
| `check` | `--rules <file\|->`, `--waived`, `--exit-code` | `CheckReport`: counts by kind, top targets, one row per violation | `check` |
| `pkgs` | `<path>...` `--format text\|json\|edges` | package → package edges; `edges` is one `from to` line per edge | `dependencies` at depth 1 |
| `view` | `--level layer\|dir\|package\|level`, `--format text\|json\|mermaid\|dot` | groups and counted edges; violations marked | `view` |
| `split` | `<path>...` `--by layer\|level\|dir`, `--max-parts`, `--max-packages`, `--max-waves`, `--format text\|json\|mermaid` | `Split`: parts by wave with `owns`, `depends_on`, `callers` | `split` |
| `overlaps` | `--tasks <file\|->` (JSON list of `TaskOwns`), `--depth` | `Overlap` rows | `overlaps` |
| `chunks` | `<path>...` `--target-lines` | `Chunk` rows in reading order | `chunks` |
| `readme` | `--write` or `--check`, `--file README.md` | the structure section; with `--check`, what differs | `view` |
| `query` | one `Query` as JSON on standard input | one `Result` on standard output; the typed path for a runner without MCP (pi) | any |
| `serve` | `--mcp` (stdio) | runs the MCP server of 7.2 | — |

Exit status: 0 on success, 2 on a usage error, 1 on a runtime error. `check` exits 0 with violations unless
`--exit-code` is given; `readme --check` exits 1 when the section differs. Neither is wired to a hook, a land step
or a Makefile prerequisite (D3).

Not in this verb: plan lanes, routes and dispatch (`--plan`, `--run`, `--agent`, `--contract`, `--emit-dir` today).
Those belong to `flow`, which calls `Query{op: split}` and `Query{op: overlaps}` when it is built.

### 7.2 The same queries as a typed tool

Two surfaces over the one `Query` type, both declared as capabilities (access catalog T38):

| Capability id | Kind | Invocation | Reaches |
| --- | --- | --- | --- |
| `cli:graph` | `cli` | `command: claude-code`, `args: [graph]`, `check: [claude-code, graph, stats, --sync, skip]` | every agent and runner, pi included (pi runs `--no-mcp`) |
| `mcp:graph` | `mcp` | `transport: stdio`, `command: claude-code`, `args: [graph, serve, --mcp]`, `tools:` the rows below, each `access: read`, `idempotent: true` | agents on the `cli` runner |

`access` is `read`: the only write is the tool's own database under `state/`.

| Tool | Arguments (JSON Schema generated from the Go struct) | Returns |
| --- | --- | --- |
| `graph_symbol` | `names []string`, `kind?`, `limit?` | `nodes` |
| `graph_callers` | `symbols []string`, `depth?`, `min_tier?`, `tests?`, `limit?` | `hits` |
| `graph_callees` | same | `hits` |
| `graph_implementers` | `targets []string` | `hits` |
| `graph_dependents` | `targets []string`, `depth?`, `limit?` | `hits`, `pkg_edges` |
| `graph_impact` | `targets []string` or `diff string`, `depth?`, `history?` | `hits` grouped by depth |
| `graph_cycles` | `level?` | `cycles` |
| `graph_check` | `targets? []string` (limit to these packages) | `check` |
| `graph_view` | `level` (`layer`, `dir`, `package`, `level`), `targets?` | `view` |
| `graph_split` | `paths []string`, `by?`, `max_parts?` | `split` |
| `graph_chunks` | `paths []string`, `target_lines?` | `chunks` |

Every tool result is the `Result` JSON as structured content plus a text rendering of at most 200 rows; `more` and
`unresolved` tell the agent when to narrow. `root` is fixed to the server's working directory, so an agent cannot
point the tool at another checkout by argument.

## 8. Dependencies outside the standard library

| Module | Licence | Used by | Why |
| --- | --- | --- | --- |
| `golang.org/x/tools` (`go/packages`) | BSD-3-Clause | `codegraph/extract` | Loads and type-checks packages the way the `go` command does, offline from export data; resolves receiver, interface and embedded-method calls. Today's `go.mod:17` has v0.52.0 |
| `modernc.org/sqlite` | BSD-3-Clause | `store/sqlite` | SQLite without cgo; today's `go.mod:19` has v1.63.0 |
| `github.com/BurntSushi/toml` | MIT | `codegraph/layers` | Decodes `layers.toml` and reports unknown keys; already chosen by the main plan for vendor config |
| `github.com/modelcontextprotocol/go-sdk` | MIT at v1.0 with new contributions under Apache-2.0 (confirm in its `LICENSE` when added) | `codegraph/serve` | Official SDK; `mcp.AddTool` derives a tool's input and output JSON Schema from Go structs and serves stdio. v1.8.0 targets Go 1.25+ (D5) |

Standard library only: Go syntax (`go/parser`, `go/ast`, `go/token`), type checking (`go/types`, driven by
`go/packages`), hashing, JSON, git through `os/exec` in `platform/proc`, worker pool in `sync`, Mermaid and DOT text.
Not added now: a tree-sitter runtime for other languages (D6): `github.com/tree-sitter/go-tree-sitter` (MIT) needs
cgo; `github.com/odvcencio/gotreesitter` (MIT) is pure Go and was not evaluated here.

Sources: go-arch-lint configuration (<https://context7.com/websites/deepwiki_fe3dback_go-arch-lint>), MCP Go SDK
(<https://eseospace.com/blog/build-mcp-server-go>, the `hello` example in the SDK repository), gotreesitter
(<https://golangweekly.com/link/181340/rss>).

## Phases

Wave gate, every commit (no test command exists in this feature):

```bash
set -o pipefail
cd "$NEW_ROOT" && go build ./... && go vet ./...
```

Dispatch shape: `agents dispatch --waves <plan>` over the task list, because the steps are few and mostly
sequential on one package; a lane plan would add no width. Width is bounded by `internal/tools/codegraph` being one
package: steps 3–7 touch it in turn. Steps that own disjoint packages are marked parallel-safe.

### 9. Build order inside the feature

"Old tree" = `/Users/edotau/.claude`, used read-only as real input through `--root`. Each live check is a command
and what its output must show; the control is a command whose output must differ on the wrong behaviour.

**Phase 0 — Baseline (no commit).** Save to the session scratch directory:
`cd /Users/edotau/.claude && go list -f '{{.ImportPath}} {{join .Imports " "}}' ./internal/... ./cmd/...` (140
packages, 1305 internal import edges on 2026-12-04) and `claude-code plan partition internal cmd --format json`.
Later steps compare against these.

**Phase 0.1 — README and rule file, before any code.** Create `README.md` (section 3, structure block written by
hand in the generator's format), `layers.toml` (section 6), `go.mod`. Bring `AGENTS.md`, `CLAUDE.md`, `Makefile`
through the edit pass (section 10 lists the codegraph lines). Live check: `rtk ls` shows the five files and no
`.go` file. Agent: main. Owner approves the layout by approving this commit.

**Phase 1.1 — Layer check and README from import lines only.** Create `cmd/claude-code`, `internal/cli` (verb
`graph` with `check`, `view`, `pkgs`, `readme`), `internal/platform/fsx`, `internal/platform/proc`, `internal/core/graph`
(the types of sections 4.1–4.7), `internal/tools/codegraph/layers` (decode, check, tree and Mermaid rendering),
and in `internal/tools/codegraph/extract` the import scanner (`go/parser` with `parser.ImportsOnly`). No database.

- `claude-code graph pkgs --root /Users/edotau/.claude --format edges internal cmd | wc -l` prints 1305, and its
  sorted output equals the Phase 0 `go list` capture rewritten as `from to` lines.
- `claude-code graph check` in the new tree prints `0 violations` and lists the 7 packages with their layers.
- Control: `printf 'schema=1\n[[layer]]\nname="cli"\ndirs=["internal/cli/**"]\nabout="x"\n[[layer]]\nname="platform"\ndirs=["internal/platform/**","internal/core/**","internal/tools/**","cmd/**"]\nabout="x"\nwithin="free"\n' | claude-code graph check --rules -`
  reports one `upward` row per package `internal/cli` imports, and `cmd/claude-code → internal/cli` as allowed.
- `claude-code graph readme --write` then `git diff README.md` shows only the structure block changed;
  `claude-code graph readme --check` exits 0; after `mkdir internal/platform/zz && printf 'package zz\n' >
  internal/platform/zz/z.go` it exits 1 and names `internal/platform/zz` under `added` (remove the directory afterwards).

**Phase 2.1 — Database and syntax-tier index.** Create `internal/store/sqlite`; in `internal/tools/codegraph` the
schema, `Sync` steps 1–4 and 8 of section 5, `stats`, `symbol`, `dependents`, `dependencies`; in `extract` the Go
syntax extractor (symbols with `end_line`, `declares`, `imports`, syntax-tier `calls` and `references`).

- `claude-code graph sync --root /Users/edotau/.claude --syntax-only` prints a file count within 1% of
  `git -C /Users/edotau/.claude ls-files | wc -l` for indexed languages and `typed_packages: 0`; a second run prints
  `parsed: 0`.
- `touch internal/cli/graph.go && claude-code graph sync` prints `parsed: 0` (hash unchanged). Control: append a
  blank line to that file; the run prints `parsed: 1`.
- `claude-code graph dependents internal/core/graph` lists `internal/cli`, `internal/tools/codegraph` and its
  sub-packages and nothing from `internal/platform`.

**Phase 3.1 — Typed resolution.** In `extract`, the `go/packages` loader and the edge writer for `exact` calls,
references, `sig`, interface fan-out (`inferred`) and `implements`; in `codegraph`, `Sync` steps 5–6, `callers`,
`callees`, `implementers`. Adds `golang.org/x/tools`.

- `claude-code graph callers sym:internal/tools/codegraph/layers.Check` lists the `cli` function that calls it with
  `tier exact` and a `file:line` that `rtk rg -n 'layers\.Check\(' internal` confirms.
- `claude-code graph implementers sym:internal/core/graph.Querier` lists the `codegraph` index type.
- `claude-code graph stats --root /Users/edotau/.claude` shows `typed_packages` at or near 140 and `dropped_calls`
  as a number; `claude-code graph callers --root /Users/edotau/.claude sym:internal/dev/codegraph.Graph.Partition`
  lists `plans.(*PartitionResult).assignPartitions` (`internal/dev/plans/partition.go:197`).
- Control: introduce a type error in one new-tree file (an undefined name), run `graph sync`; `stats` shows
  `fallback_files: 1` and that file's calls at tier `extracted`; revert, sync, `fallback_files: 0`.
- Order inside this phase: 3.1 re-types every local package whenever any Go file changed (the conservative rule of
  the Astra draft). 3.3 then narrows it to the `api_hash` rule of section 5 step 4, and lands only when
  `claude-code graph sync` after a real edit and `claude-code graph sync --full` print the same `stats` counts and
  the same `graph callers` rows for three symbols in the edited package's importers.

**Phase 4.1 — History, impact, cycles.** `co_change` (step 7), `impact` with `--diff`, `cycles`.

- `claude-code graph impact --root /Users/edotau/.claude internal/dev/codegraph --depth 1` lists the five importing
  files of section 1.3 with reason `imports`.
- `claude-code graph impact --diff HEAD~1..HEAD` in the new tree lists the changed symbols' callers.
- `claude-code graph cycles --root /Users/edotau/.claude --level dir` prints the directory-level cycles the old
  partition view showed as two-way edges (`internal/cli` ↔ `internal/cli/menu`, 26 and 23 imports).

**Phase 5.1 — Split and overlaps.** `split`, `overlaps`.

- `claude-code graph split --root /Users/edotau/.claude internal cmd --by level --format json` prints
  `intra_wave_edges: 0`, every part's `depends_on` naming earlier waves only, and no path in two `owns` lists
  (`jq '[.split.parts[].owns[]] | length == (unique | length)'` prints `true`).
- Control: the Phase 0 capture of today's `plan partition` has 58 edges among its 9 wave-2 partitions; the new
  `--format mermaid` output has no arrow between two nodes of one wave.
- `printf '[{"id":"a","owns":["internal/core/graph"]},{"id":"b","owns":["internal/cli"]}]' | claude-code graph
  overlaps --tasks -` prints one overlap `b → a`, reason `imports`.

**Phase 6.1 — Chunks.** `chunks` from symbol spans.

- `claude-code graph chunks internal/tools/codegraph --target-lines 300 --format json`: every span starts at a
  symbol's `line` and ends at an `end_line`; summed span lines equal the files' declaration lines; chunk 1 holds a
  package that imports no other package in scope.

**Phase 7.1 — Views and layer-level picture.** `view --level layer|dir|package|level` in text, Mermaid and DOT;
`readme` switches to it and gains edge counts. Parallel-safe with Phase 6.1 (owns `layers` rendering files only).

- `claude-code graph view --level layer --format mermaid` shows one node per layer that has code and arrows only
  downward; `claude-code graph readme --check` exits 0 after `--write`.

**Phase 8.1 — Other languages.** In `extract`: Markdown (prompt files: links and backticked paths become
`references` to file, package and symbol nodes; a target that does not resolve is listed), then TypeScript and
Python import scanning (imports and top-level symbols, tier `extracted`). Parallel-safe: one file per language.

- `claude-code graph dependents --root /Users/edotau/.claude file:internal/hooks/wthook/route.go` lists
  `rules/workflow-tree.md` (it names that path).
- `claude-code graph stats --langs --root /Users/edotau/.claude` shows non-zero `typescript` (the `mods/` plugins)
  and `markdown` rows.

**Phase 9.1 — Typed tool.** `internal/tools/codegraph/serve` and `graph serve --mcp`; capability rows `cli:graph`
and `mcp:graph` written down for the capability registry to pick up when it exists.

- `printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}' '{"jsonrpc":"2.0","method":"notifications/initialized"}' '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | claude-code graph serve --mcp`
  returns the 11 tool names of section 7.2, each with an `inputSchema`.
- One agent session with the server configured answers "who calls `layers.Check`" with the same rows as
  `graph callers`.

**After Phase 9.1 the feature is finished**; only then is the question of tests for it put to the owner (D9).

## Tasks

Leaf rules (once): a leaf edits only its `owns` paths, runs `go build ./... && go vet ./...`, runs no test and
writes no test file, fixture or helper; the main session runs each live check at the head. `leaf:` is the wave
package; `Agent:` defaults to the Databricks arm (Sonnet), main for prompt files and live checks.

- [ ] Phase 0.1 Write `README.md`, `layers.toml`, `go.mod`; edit-pass `AGENTS.md`, `CLAUDE.md`, `Makefile` —
  leaf: 0.1 — Agent: main — Blocked by: owner approval of section 2 — verify: `rtk ls` shows no `.go` file —
  owns: `README.md`, `layers.toml`, `go.mod`, `AGENTS.md`, `CLAUDE.md`, `Makefile`
- [ ] Phase 1.1 Types of sections 4.1–4.7 — leaf: 1.1 — Agent: sonnet — Blocked by: 0.1 —
  verify: `go vet ./internal/core/...` — owns: `internal/core/graph/`
- [ ] Phase 1.2 Helpers: atomic write, canonical path; child process and git NUL output — leaf: 1.2 —
  Agent: sonnet — Blocked by: 0.1 (parallel-safe with 1.1) — verify: `go vet ./internal/platform/...` —
  owns: `internal/platform/fsx/`, `internal/platform/proc/`
- [ ] Phase 1.3 Rule file decode, check, tree and Mermaid rendering; import scanner — leaf: 1.3 — Agent: sonnet —
  Blocked by: 1.1, 1.2 — verify: Phase 1.1 control command reports `upward` rows —
  owns: `internal/tools/codegraph/layers/`, `internal/tools/codegraph/extract/imports.go`
- [ ] Phase 1.4 `main`, verb dispatch, `graph check|view|pkgs|readme` — leaf: 1.4 — Agent: sonnet —
  Blocked by: 1.3 — verify: `graph pkgs --root /Users/edotau/.claude --format edges internal cmd | wc -l` = 1305 —
  owns: `cmd/claude-code/`, `internal/cli/`
- [ ] Phase 1.V Run the four Phase 1.1 live checks; regenerate the README block — leaf: 1.V — Agent: main —
  Blocked by: 1.4 — owns: `README.md`
- [ ] Phase 2.1 SQLite open and migrate — leaf: 2.1 — Agent: sonnet — Blocked by: 1.V —
  verify: `go vet ./internal/store/...` — owns: `internal/store/sqlite/`
- [ ] Phase 2.2 Go syntax extractor (symbols, declares, imports, syntax-tier calls and references) — leaf: 2.2 —
  Agent: sonnet — Blocked by: 1.V (parallel-safe with 2.1) — verify: `go vet ./internal/tools/codegraph/extract` —
  owns: `internal/tools/codegraph/extract/gosyntax.go`
- [ ] Phase 2.3 Schema, `Sync` steps 1–4 and 8, `stats`, `symbol`, `dependents`, `dependencies`; their verbs —
  leaf: 2.3 — Agent: sonnet — Blocked by: 2.1, 2.2 — verify: second `graph sync` prints `parsed: 0` —
  owns: `internal/tools/codegraph/{schema,sync,query}.go`, `internal/cli/graph.go`
- [ ] Phase 3.1 Typed loader and exact edges, `implements`, interface fan-out — leaf: 3.1 — Agent: opus —
  Blocked by: 2.3 — verify: `graph callers sym:internal/tools/codegraph/layers.Check` shows `tier exact` —
  owns: `internal/tools/codegraph/extract/gotypes.go`, `internal/tools/codegraph/sync_typed.go`, `go.mod`
- [ ] Phase 3.2 `callers`, `callees`, `implementers` queries and verbs — leaf: 3.2 — Agent: sonnet —
  Blocked by: 3.1 — verify: the Phase 3.1 type-error control shows `fallback_files: 1` —
  owns: `internal/tools/codegraph/query_sym.go`, `internal/cli/graph.go`
- [ ] Phase 3.3 Narrow the typed pass to dirty packages by `api_hash` — leaf: 3.3 — Agent: opus —
  Blocked by: 3.2 — verify: incremental and `--full` sync print equal `stats` after a real edit —
  owns: `internal/tools/codegraph/sync_typed.go`
- [ ] Phase 4.1 `co_change`, `impact`, `cycles` — leaf: 4.1 — Agent: sonnet — Blocked by: 3.2 —
  verify: `graph impact --root /Users/edotau/.claude internal/dev/codegraph --depth 1` lists five importing files —
  owns: `internal/tools/codegraph/{history,impact,cycles}.go`, `internal/cli/graph.go`
- [ ] Phase 5.1 `split`, `overlaps` — leaf: 5.1 — Agent: opus — Blocked by: 4.1 —
  verify: `intra_wave_edges: 0` on the old tree — owns: `internal/tools/codegraph/split.go`, `internal/cli/graph.go`
- [ ] Phase 6.1 `chunks` — leaf: 6.1 — Agent: sonnet — Blocked by: 5.1 —
  verify: every span boundary is a symbol boundary — owns: `internal/tools/codegraph/chunk.go`
- [ ] Phase 7.1 `view` levels in text, Mermaid, DOT; README edge counts — leaf: 7.1 — Agent: sonnet —
  Blocked by: 4.1 (parallel-safe with 5.1, 6.1) — verify: `graph readme --check` exits 0 after `--write` —
  owns: `internal/tools/codegraph/layers/render.go`, `internal/tools/codegraph/view.go`
- [ ] Phase 8.1 Markdown extractor — leaf: 8.1 — Agent: sonnet — Blocked by: 2.3 —
  verify: `graph dependents --root /Users/edotau/.claude file:internal/hooks/wthook/route.go` lists
  `rules/workflow-tree.md` — owns: `internal/tools/codegraph/extract/markdown.go`
- [ ] Phase 8.2 TypeScript and Python import scanners — leaf: 8.2 — Agent: kimi — Blocked by: 2.3
  (parallel-safe with 8.1) — verify: `graph stats --langs` shows a `typescript` row —
  owns: `internal/tools/codegraph/extract/{typescript,python}.go`
- [ ] Phase 9.1 MCP server and `graph serve` — leaf: 9.1 — Agent: sonnet — Blocked by: 6.1, 7.1 —
  verify: `tools/list` returns 11 tools — owns: `internal/tools/codegraph/serve/`, `internal/cli/graph.go`, `go.mod`
- [ ] Phase 9.V Run every live check of section 9 at the head; edit-pass the prompt files of section 10 —
  leaf: 9.V — Agent: main — Blocked by: 8.1, 8.2, 9.1 — owns: `rules/`, `skills/`, `CLAUDE.md`

`internal/cli/graph.go` and `go.mod` are named by several tasks; they are sequential through `Blocked by`, except
8.x and 9.1, where the main session adds the verb lines at fan-in.

## 10. Prompt files that describe this feature today, and their edit pass

| File and lines (today) | Says | Edit pass |
| --- | --- | --- |
| `CLAUDE.md:52` (guideline 3) | "Route by scale via `claude-code plan partition <path>...`" | `claude-code graph split <path>...`; drop "(`direct` vs `swarm`…)" pointer text that names `rules/workflow-tree.md` sections that no longer exist; add `graph` to the How-to table with `rules/` pointer; remove the `rtk go test` first command (no tests) |
| `rules/workflow-tree.md:29-32` (Scope tiers) | partition "uses the incremental codegraph by default (`--by-dir` falls back…)", Wave-1 hub isolation, `--plan` and `--group-indirect` | Verb becomes `graph split`; "Wave-1 hub isolation" becomes "waves are import levels (or layers), lowest first"; `--by-dir` becomes `--by dir`; the `--plan` sentence moves to the flow feature's rule and is deleted here until that exists |
| `rules/workflow-tree.md` (Direct or lane paragraph) | names `internal/hooks/wthook/route.go`; "reached only through importers in the code graph" | Remove the path; keep the sentence only when the hook is rebuilt, then as `Query{op: overlaps}`; remove "the package tests" and every land-test sentence (test content) |
| `skills/subagent-workflows/SKILL.md:24` | "Go fills what it can decide (`claude-code plan partition --format json`)" | `claude-code graph split --format json`; the `subtree_index` skeleton is `graph view --level package` plus `graph callers` |
| `skills/subagent-workflows/SKILL.md:103-104` | "dependency-minimized disjoint partitions via the incremental codegraph (isolating high-fan-in hubs into Wave 1…)" | "disjoint parts in import-level waves; a wave has no import inside it" |
| `skills/subagent-workflows/references/lane-orchestrator.md:41` | step 1 "Partition: `plan partition` (graph-first default with Wave-1 hub isolation; `--by-dir`…)" | same rewording; `Part.depends_on` replaces the hub wording |
| `skills/subagent-workflows/references/package-contracts.md:10-18`, `:69` | `plan partition` with `--read-only --run` and `--contract --run`; example citing `internal/cli/plan.go:cmdPlanPartition` | Discovery is `graph split` and `graph chunks`; the `--run` forms are removed until the flow feature has them; the example citation becomes a new-tree symbol |
| `docs/reference/workflow-tree-details.md:55-57` | counts and mode "are the ones `plan partition` reports" | `graph split` |
| `rules/rtk.md` (Code search) | "symbols use `claude-code agents find`" | "symbols use `claude-code graph symbol`, callers `graph callers`" |
| `rules/quality.md` (Code Quality Checklist) | caps enforced by `make lint` | add one line: "imports go downward through `layers.toml`; `claude-code graph check` reports violations" (a report, D3) |
| `agents/Plan.md` (Procedure, Useful commands) | lists `rtk rg`, `rtk go list` | add `claude-code graph impact|dependents|split` as the evidence commands for Step 2 |
| new: `rules/codegraph.md` (path-scoped to `layers.toml`, `internal/tools/codegraph/**`) | — | the verb table of 7.1, the tier meanings, the `[[allow]]` rule; about 40 lines |

Every row also gets the general pass from the main plan: test passages removed, old `internal/` paths removed,
nothing described that the new code does not do yet.

## Decisions

- [ ] **D1 — Where codegraph lives.** Today: `internal/dev/codegraph`, imported by `plans`, `cli` and a hook.
  (a) `internal/tools/codegraph` with types in `internal/core/graph` — agents use it as a capability and `flow`,
  `hooks`, `memory` use the types through an interface; 2 directories. (b) `internal/platform/codegraph` — rank 0, but it
  needs SQLite and `x/tools`, which breaks "platform is standard library only". (c) a separate module and binary — no
  layering question, but a second install and no shared types. Recommended: (a). Blocks: Phase 1.1. Answer: —
- [ ] **D2 — SQLite or one file.** Today: SQLite, about 10 MB per checkout. (a) SQLite — indexed lookups by
  `(dst, kind)`, one transaction per sync, a hook can answer one overlap query without loading the graph; costs the
  `modernc.org/sqlite` dependency and `store/sqlite` as a required package. (b) one JSON or gob snapshot — no
  dependency; every query loads the whole graph (old tree: 1,950 files, 142 packages; with symbol-level call edges
  the edge count grows by an order of magnitude over today's file → package rows) and a sync rewrites the whole
  file. Recommended: (a). Blocks: Phase 2.1. Answer: —
- [x] **D3 — Does the layer check block anything.** Today: no check exists. (a) report only: `graph check` exits 0,
  `--exit-code` is opt-in, nothing calls it (R40). (b) `make vet` runs `graph check --exit-code`, so a violation
  fails the build gate. (c) the land step refuses a lane with a new violation. (b) and (c) are new gates and need
  the owner's yes. Recommended: (a) now; revisit after the tree has 20 packages and the report has been read a few
  times. Blocks: nothing. Answer: (a) — owner (2026-12-04): no blocking gate.
- [ ] **D4 — Rule file format.** (a) TOML `layers.toml`: comments, ordered `[[layer]]`, unknown-key errors, parser
  already chosen (MIT). (b) YAML: same expressiveness, matches skill stage blocks, indentation carries meaning.
  (c) JSON: standard library, no comments, so reasons for exceptions have nowhere to live but a `reason` field.
  (d) derive the rules from the README tree itself: one file, but a parser for a diagram. Recommended: (a).
  Blocks: Phase 0.1. Answer: —
- [ ] **D5 — MCP: SDK or hand-written.** Today: no MCP module in `go.mod`. (a) `modelcontextprotocol/go-sdk`
  (v1.8.0, Go 1.25+): schemas derived from the Go structs, protocol revisions tracked upstream; one dependency with
  its own transitive set. (b) hand-written JSON-RPC over stdio for `initialize`, `tools/list`, `tools/call`: about
  200 lines, schemas written or generated by our own reflection, we track protocol changes. Recommended: (a)
  ("third-party for protocols"). Blocks: Phase 9.1. Answer: —
- [ ] **D6 — How deep the other languages go.** Today: Go only. (a) import and top-level-symbol scanners on the
  standard library for Markdown, TypeScript, Python (tier `extracted`, no call edges). (b) add a tree-sitter
  runtime for call edges in those languages: cgo (`tree-sitter/go-tree-sitter`) or pure Go
  (`odvcencio/gotreesitter`, 206 grammars, not evaluated). The new tree is Go plus Markdown prompts plus three
  TypeScript plugins. Recommended: (a); (b) when a non-Go codebase is a real target. Blocks: Phase 8. Answer: —
- [ ] **D7 — Standard-library interfaces in `implements`.** (a) local interfaces only. (b) also a fixed list
  (`error`, `fmt.Stringer`, `io.Reader`, `io.Writer`, `io.Closer`, `context.Context`, `sort.Interface`). (b) makes
  "who implements `io.Writer`" answerable and adds an edge to most types with a `String` method. Recommended: (a).
  Blocks: Phase 3.1. Answer: —
- [ ] **D8 — `layers.toml` in the first commit.** The ruling says the README goes in before any code. (a) README
  and `layers.toml` together: the rule file is data, and the generator can prove they agree at step 1. (b) README
  only; `layers.toml` arrives with the tool. Recommended: (a). Blocks: Phase 0.1. Answer: —
- [ ] **D9 — When "the feature is finished" for the no-tests ruling.** (a) after Phase 9.1 (typed tool).
  (b) after Phase 7.1 (everything but other languages and MCP). Recommended: (a). Blocks: nothing. Answer: —
- [ ] **D10 — Verb name.** (a) `claude-code graph`. (b) `claude-code codegraph`. (c) keep `plan partition` and add
  the rest under `plan`. Recommended: (a); `plan` returns with the flow feature and calls the same queries.
  Blocks: Phase 1.1. Answer: —
- [ ] **D11 — `ambiguous` edges.** (a) store up to 5 candidates per call, hidden unless `--min-tier ambiguous`.
  (b) drop every unresolved call (gleann's rule as stated in the brief). (a) costs rows that default queries never
  read; (b) loses "possibly called from" for files that fell back to syntax. Recommended: (a) with the cap, because
  the fallback case is exactly when a reader wants the candidates. Blocks: Phase 2.1. Answer: —

- [ ] **D12 — Same-layer imports by default.** (a) `isolated`: two directories of one layer do not import each
  other unless the layer says `within = "free"`; every peer import is a `sideways` row someone has to decide on.
  (b) `free` by default with explicit forbid rows (the Astra draft). The old tree's problem was 47 imports into one
  misplaced UI package from its peers and from below; under (b) the peer half would not have been reported.
  Recommended: (a). Blocks: Phase 0.1. Answer: —
- [ ] **D13 — Go build contexts.** Today: none; files are parsed regardless of build tags. (a) one context, the
  host's (`darwin/arm64` on the Mac, R19), named in `Snapshot.context`; a file excluded by its build constraint is
  indexed at tier `extracted` only. (b) one typed load per named context (the Astra draft: a snapshot per
  GOOS/GOARCH/tags), which multiplies sync time by the number of contexts. Recommended: (a) until a second target
  (Linux container, WSL) has code that differs. Blocks: Phase 3.1. Answer: —
- [x] **D14 — Multi-binary `cmd/` reach rule.** Approved 3 binaries (owner, 2026-12-04): `claude-code`, `.hookd`,
  `.rtkwrap` (`cmd/goanalyze` dropped; Go complexity/comment checks fold into `graph check`). Split `main`
  (`cmd/claude-code/**`, `next-lower`) and `main-slim` (`cmd/harness-hook/**`, `cmd/rtkwrap/**`, `any-lower`,
  `within = "isolated"`). Blocks: Phase 0.1 (`layers.toml`). Answer: (a) — 3 binaries approved.
- [ ] **D15 — Blank-import registration audit.** Today `cmd/claude-code` and `cmd/harness-hook` use `_ "..."` blank
  imports to register drivers and memory shadow; `survey-go-projects.md` recommends explicit constructors. (a) Report
  blank imports of local packages in `graph check` as `kind: blank_import` (report only, R40). (b) Do not check blank
  imports. Recommended: (a) for local packages so initialization order is always explicit. Blocks: nothing. Answer: —

## Risks

| Risk | Catcher |
| --- | --- |
| `go/packages` needs the `go` command and a buildable module; a tree that does not build gives no `exact` edges | `Snapshot.typed_packages` and `fallback_files` on every result; Phase 3.1 control |
| First typed load of a large tree is slow (not measured; the old tree is 140 packages) | Phase 3.1 records the wall time of `graph sync --full --root /Users/edotau/.claude`; over 30 s means `graph sync` in a hook path must use `--sync skip` |
| `api_hash` misses a change that alters callers (an unexported method satisfying an interface) | `implements` is recomputed for every dirty package (step 6); `graph sync --full` is the reference to compare with |
| Level waves on the old tree may be many and thin | Phase 5.1 prints the wave count; `--max-waves` merges and reports the edges it folded in |
| The hand-written README block differs from the generator's bytes | Phase 1.1's `git diff README.md` after the first `--write` is read once |
| Interface fan-out floods `callers` of a common method name | those edges are `inferred`; `--min-tier extracted` removes them; `Hit.tier` marks them |
| A copied lane database carries stale rows | hashes decide per file; `graph sync --full` on a lane must print the same `stats` as the incremental run |
| gleann's design was taken from the brief, not re-read | research pending: read its extractor before Phase 3.1 and note any difference here |

## Differences from the Astra draft

Job `20261204T084419.935-codex` finished (16m20s, `databricks-gpt-6-astra`); its report is
`/Users/edotau/.claude/memory/reports/2026-12-04-research-20261204T084419.935-codex.md` (1,343 lines, eight
sections). It did not run the partition command; this file did (section 1.4).

**Its claims checked against the code.** All of these hold: `store.go:19` imports `internal/agent/wire`; methods
are stored as `func` with no receiver (`extract_go.go:104-107`); change detection is mtime and size only; the
hook's budget, cache and missing sync; the second chunk entry `agents dispatch --partition-plan`; the chunker's
second Go parse and 16-byte hash; hub edges hidden in Mermaid. None was found wrong. One it could not have known:
the rulings' line numbers it cites (305–338) are 268–301 at this file's snapshot.

**Folded in from it.** The three missed callers and the renderer and hook facts (section 1.3); `Basis` on a hit,
with history as a one-hop suggestion that never chains (4.2, 4.10); no workflow word in `Split`, whole packages
per part, ordering through unselected packages (4.8); no type load behind the read-only tool, and
`stale_packages` (4.5, 4.10); `complete` on the check report (4.6); the `graph query` stdin verb (7.1); the
conservative typed pass first, the `api_hash` narrowing as its own step with an equality check (Phase 3, task
3.3); build contexts as a decision (D13).

**Disagreements.**

| Topic | Astra draft | This design | Reasoning |
| --- | --- | --- | --- |
| Directory structure | Declines to propose one; a three-layer bootstrap (`analysis`, `interface`, `entry`) with `internal/codegraph` | Full tree in section 2; `internal/tools/codegraph` plus `internal/core/graph` | The request asks for the tree, and the README must hold the approved structure before code. A bootstrap layout would be re-approved at every later feature |
| Node ids | Opaque `p_<64 hex>`, `s_<64 hex>`; friendly selectors are a separate input form | Readable `pkg:…`, `file:…`, `sym:…` | The memory catalog's `LinkRef` already writes `pkg:internal/bank` and `sym:internal/bank.Op`; one string must serve both. Readable ids also survive a rebuild and can be typed by a person. Its point that a display name is not unique is met by including the package directory |
| Rule file | Strict JSON `codegraph.json`, no format dependency; ranks written as numbers; layout and rules as separate lists | TOML `layers.toml`; order is rank; a layer owns its directories | A person writes this file and each exception needs a reason beside it. Numbers must be renumbered to insert a layer. JSON stays available as D4 (c) |
| Same-layer imports | Allowed by default | Isolated by default | D12 |
| Exceptions | None in the first version | `[[allow]]` with a required reason and optional date; unused rows reported | The first tree needs none, and the example ships none. Without the mechanism the first real exception is either a widened layer or an ignored report |
| `check` exit status | 1 on any finding, 3 on incomplete coverage | 0 unless `--exit-code`; incomplete is said in the report | R40: a report, not a gate (D3). Its "never print a clean pass on a partial scan" is adopted through `complete` |
| Storage shape | Immutable generations: every sync copies all rows into a new snapshot; JSON payload columns; `os.UserCacheDir()` | One current graph per checkout, updated in place in one transaction; scalar columns; under the harness state directory | SQLite's transaction already gives readers a consistent view. Copying every row per sync is the cost its own text flags. Scalar columns make `callers` an index lookup without JSON expression indexes. The state directory is where the other catalogs put carriers; its cache-directory choice is reasonable if the owner prefers disposable caches outside `state/` |
| Queries and syncing | Queries never index; a stale index is an error (`stale_snapshot`) unless `allow_stale` | Shell queries sync first; tool and hook queries run the syntax pass only | An agent that must run a second command before every answer will skip the tool. The cheap pass keeps imports and symbols current; the expensive one stays explicit |
| Other languages | tree-sitter through cgo for JavaScript, TypeScript, Python as part of finishing the feature; also `golang.org/x/mod` | Standard-library scanners for imports and top-level names, plus Markdown; tree-sitter is D6 | cgo ends single-command cross-builds for a tree whose non-Go code is three plugins. The scanners claim only imports at tier `extracted`, which is the part layering and blast radius use. It has no Markdown extractor; prompt files are most of what gets copied, and stale path references in them are what the edit pass is looking for. `go.mod` needs one line read at step 1 and `go/packages` reports modules from step 3 |
| Interface calls | One implementer = `inferred`, several = `ambiguous` | Every fan-out edge is `inferred`; `ambiguous` only for syntax-only candidates | Whether one or five types implement an interface today is not a difference in how the edge was derived, and it changes when a type is added. Both drafts store the exact edge to the interface method |
| Symbol kinds | Adds `field`, `lambda`, `initializer`, `class` | None of these | A call inside a function literal belongs to the enclosing declaration here. Fields double the node count for no query in section 7. `class` arrives with a language that has one |
| Typed tool | `codegraph.query` through a stdin adapter and `jsonschema-go`; no MCP | The stdin verb and an MCP server | The access catalog models tools as capabilities of kind `cli` and `mcp`; the MCP SDK already brings `jsonschema-go`. D5 keeps the choice open, with the stdin verb in either case |
| Verb | `claude-code codegraph` | `claude-code graph` | D10 |
| Split packing | Workers cap concurrency, not part count | `max_parts` caps parts per wave | Both keep waves edge-free. A cap per wave matches how a wave is dispatched in one message; its version is the result of `--max-parts 0` |
| Scope | Eight sections; nothing on capabilities, `LinkRef`, orchestration `indirect` edges or the prompt edit pass | Sections 2, 3, 7.2, 10 and the catalog fit in 4.1 and 4.8 | Asked for in this brief |
