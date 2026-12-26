# Layer Architecture (`internal/assets/layers.toml` and `claude-code graph check`)

The repository enforces a strict 14-rank downward dependency graph declared in
[internal/assets/layers.toml](../../internal/assets/layers.toml) (with optional working-tree override `layers.toml` at
the repo root) and audited by `claude-code graph check` (`internal/tools/codegraph/layers`).

## 1. The 14 Layers (Lowest to Highest)

Cross-rank imports point downward. Within a rank, `within` controls whether distinct units may import each other.
`main` and `main-slim` share rank 13. The checker reports violations and applies explicit waivers.

| Rank | Layer name | Directories (`dirs`) | `within` | `reach` | `external` | Role |
| --- | --- | --- | --- | --- | --- | --- |
| `0` | `platform` | `internal/platform/*/**`, `internal/assets/**` | `isolated` | `any-lower` | `std` | OS/fs/proc/text/redact/shell helpers and embedded data; stdlib only |
| `1` | `core` | `internal/core/**` | `free` | `any-lower` | `std` | Pure types and interfaces (`type`, `interface`, `const`, `method` only) |
| `2` | `store` | `internal/store/**` | `isolated` | `any-lower` | `any` | Persistence primitives: `sqlite`, `statefile`, `vault`, `ledger`, `reachdb` |
| `3` | `observe` | `internal/observe/*/**` | `isolated` | `any-lower` | `any` | Measuring, never deciding: `telemetry`, `price`, `budget`, `usageimport`, `audit` |
| `4` | `provider` | `internal/provider/**` | `isolated` | `any-lower` | `any` | Provider `registry`, `auth`, `inventory`, `databricks`, and `routing` (`classify`, `models`, `table`, `quota`, `slots`, `pick`) |
| `5` | `proxy` | `internal/proxy/**` | `isolated` | `any-lower` | `any` | Loopback model router: `msg`, `dialect`, `upstream`, `ladder`, `builtin`, `team`, `session`, `daemon` |
| `6` | `tools` | `internal/tools/*/**`, `internal/bank/**`, `internal/dbsqlx/**` | `isolated` | `any-lower` | `any` | Agent and harness tools (`codegraph`, `toolset`, `vendorcfg`, `shellwrap`, `skilldoc`, `instruction`, `mcp`, `web`, `browser`, `pki`, `analyze`, `ctxstore`, `gitx`, `remote`), `bank` (`memory/`), and `dbsqlx` memory backends |
| `7` | `driver` | `internal/driver/*/**` | `isolated` | `any-lower` | `any` | Unified `Driver` interface and one directory per vendor CLI or server |
| `8` | `workflow` | `internal/workflow/**` | `isolated` | `any-lower` | `any` | Typed workflow engine: stages, orders, gates, loops, fan-out, streaming, and step pattern runners |
| `9` | `dispatch` | `internal/dispatch/*/**` | `isolated` | `any-lower` | `any` | Child launch environment, supervised execution, tree, live socket, contract, `codemode`, `coord`, `lane` (worktrees, pool, seed, gate, collect, train, sweep), `plan`, `review`, and `eval` |
| `10` | `hooks` | `internal/hooks/**` | `isolated` | `any-lower` | `any` | Hook dispatcher and modules (`rewrite`, `guide`, `remember`, `spawn`, `quality`, `claims`, `mask`, `scan`) |
| `11` | `ops` | `internal/ops/*/**` | `isolated` | `any-lower` | `any` | `doctor`, `docsweep`, `templates`, `configure`, `install`, `migrate`, usage reports, statusline, paired devices |
| `12` | `cli` | `internal/cli/**`, `internal/verb/**`, `internal/tui/**`, `internal/gateway/**`, `internal/agents/**`, `internal/dbx/**` | `free` | `any-lower` | `any` | Top-level verb dispatch, flag parsing, interactive TUI, and gateway, agents and Databricks verb packages |
| `13` | `main` | `cmd/claude-code/**` | `isolated` | `next-lower` | `any` | Full CLI `func main` only; imports `internal/cli` (`rank 12`) and nothing below |
| `13` | `main-slim` | `cmd/hookd/**`, `cmd/rtkwrap/**` | `isolated` | `any-lower` | `any` | Slim standalone binaries (`.hookd <= 27 MiB`, `.rtkwrap < 5 ms`) that never link `cli` or vendor SDKs |

## 2. Rule Semantics (`layers.toml`)

- **`within = "isolated"` (default):** distinct peer units inside the same layer cannot import each other. A glob with
  `*` such as `internal/tools/*/**` makes each tool directory (`tools/codegraph`, `tools/skilldoc`, `tools/instruction`,
  `bank`) its own unit: `tools/codegraph` may import `tools/codegraph/extract`, but importing `tools/skilldoc` or
  `internal/bank` is reported as `sideways`. Sibling units communicate through `internal/core/*` interfaces (`rank 1`,
  where `within = "free"`) and are wired at `hooks` (`rank 10`), `ops` (`rank 11`), or `cli` (`rank 12`).
- **`reach`:** `any-lower` (default) allows importing any lower rank; `next-lower` (`cmd/claude-code`) allows importing
  only `rank - 1` (`internal/cli`).
- **`external`:** `std` (`platform` and `core`) forbids third-party module imports; `any` allows vetted third-party
  packages.
- **`declares`:** restricts top-level symbol kinds in `core` to `["type", "interface", "const", "method"]` so package
  functions and mutable globals cannot accumulate in `internal/core/**`.
- **`[[allow]]` waivers:** every waiver row (`from`, `to`, `reason`, optional `until`) requires a non-empty `reason`.
  Waivers that match no actual import edge are reported as `stale_waiver`.

## 3. Violation Kinds (`claude-code graph check`)

`claude-code graph check` is report-only by default (exits 0 per R40; pass `--exit-code` to exit 1 on findings):

| Kind | Meaning |
| --- | --- |
| `upward` | Package at rank $R$ imports a package at rank $> R$. |
| `sideways` | Package imports a peer unit in the same `within = "isolated"` layer. |
| `skip` | Package with `reach = "next-lower"` imports below `rank - 1`. |
| `external` | Package with `external = "std"` imports a third-party dependency. |
| `shape` | Package declares a symbol kind excluded by its layer's `declares` list. |
| `unassigned` | Go package directory is not claimed by any `[[layer]]` or `ignore` glob. |
| `cycle` | Import cycle among packages or layer directories. |
| `blank_import` | Local package imported via `_ "..."` blank import instead of explicit constructor wiring. |
| `stale_waiver` | `[[allow]]` entry matches no import edge. |
| `func_lines`, `file_lines`, `max_imports`, `max_nesting`, `comment_len` | Go code quality cap breaches (`<= 50` line funcs, `<= 1200` line files, `<= 25` imports, `<= 4` nesting, `<= 120` char comments). |

## 4. Commands

```bash
claude-code graph check [--rules <file|->] [--waived] [--exit-code] [--format text|json]
claude-code graph view --level layer [--format text|json|mermaid|dot]
claude-code graph readme --check
claude-code graph readme --write
claude-code memory graph [--root <dir>]   # sync per-repo map into memory/codegraph/<repo>.md
```

## 5. Package and layer map (generated)

Generated from [internal/assets/layers.toml](../../internal/assets/layers.toml) and the working tree; regenerate with
`make docs WHAT=structure FIX=1`, never by hand.

<!-- graph:structure:begin rules=c96fc249f9a5 tree=c06638366d09 -->

```text
layers.toml (lowest rank first; [x] = holds code)
├── platform  rank 0  helpers and embedded data; standard library only; no internal imports
│   ├── [x] internal/platform/*/**
│   │   ├── [x] internal/platform/fsx/  atomic write, canonical path, tree walk
│   │   ├── [x] internal/platform/paths/  config/state/repo paths, single PLANS_DIR and PLAN_DRAFTS_DIR resolver
│   │   ├── [x] internal/platform/proc/  processes, process groups, peer uid, start time, env scrub
│   │   ├── [x] internal/platform/textx/  text, frontmatter, tokenising, wrapping, secret-safe print
│   │   ├── [x] internal/platform/ansi/  ANSI codes, tables, themes (rank 0 so lower layers never import cli)
│   │   ├── [x] internal/platform/parallel/  bounded worker pool
│   │   ├── [x] internal/platform/httpx/  shared HTTP client helpers and timeouts
│   │   ├── [x] internal/platform/redact/  secret masking and redaction writers
│   │   ├── [x] internal/platform/shell/  command lexer and word sets
│   │   ├── [x] internal/platform/host/  clipboard, launchd plist helpers (OS-specific, stdlib only)
│   │   ├── [x] internal/platform/jev/  loopback Open-Jev /v1/systemone client, typed primitives, decision contracts
│   │   ├── [x] internal/platform/logx/  structured slog wrapper, level control, and canonical agent/dispatch log attributes
│   │   └── [x] internal/platform/semroute/  WordPiece tokenizer, SEMT1 int8 static embedding reader, and cosine route gate
│   └── [x] internal/assets/**
│       └── [x] internal/assets/  embedded data (defaults, templates, rule files)
├── core  rank 1  types and interfaces only; standard library only
│   └── [x] internal/core/**
│       ├── [x] internal/core/graph/  node, edge, layer, violation, query types
│       ├── [x] internal/core/ids/  every named id type and its format
│       ├── [x] internal/core/status/  one status vocabulary per kind
│       ├── [x] internal/core/route/  Resolved route, wire, runner, tier, pool, fallback
│       ├── [x] internal/core/meter/  Usage, Spend, Limit, Budget, Context
│       ├── [x] internal/core/subagents/  Run, Order, Stage, Step, Trace, Handback, Gate, Check
│       ├── [x] internal/core/reach/  Reach, LoginState, RouteState, Inventory, Exposure
│       ├── [x] internal/core/capability/  Capability, Kind, Access, ToolSpec
│       ├── [x] internal/core/memo/  Entry, Note, LinkRef, Op, Batch, recall request and result
│       ├── [x] internal/core/event/  stream event, envelope, hook input and decision types
│       ├── [x] internal/core/openitems/  Ledger, Item, State: a session's open items, which hold its Stop
│       ├── [x] internal/core/servers/  ServerSpec, ServerRuntime, Endpoint, Lease
│       └── [x] internal/core/loss/  what a translation or a codec could not carry
├── store  rank 2  persistence primitives: sqlite, statefile, vault, ledger
│   └── [x] internal/store/**
│       ├── [x] internal/store/sqlite/  the one database helper
│       ├── [x] internal/store/statefile/  versioned JSON and JSONL state files, schema registry
│       ├── [x] internal/store/vault/  sealed secrets, overlays, agent records
│       ├── [x] internal/store/ledger/  usage rows, holds, import cursors
│       └── [x] internal/store/reachdb/  model reachability, probe history, and login state rows
├── observe  rank 3  measuring, never deciding: telemetry, price, budget, usageimport, audit
│   └── [x] internal/observe/*/**
│       ├── [x] internal/observe/telemetry/  hook and dispatch timings
│       ├── [x] internal/observe/price/  price rows, lookup, cost
│       ├── [x] internal/observe/budget/  reads limits from their homes and evaluates them
│       ├── [x] internal/observe/usageimport/  one normaliser per vendor transcript, plus the wire one
│       └── [x] internal/observe/audit/  append-only audit log
├── provider  rank 4  who can be reached, and how: registry, auth, inventory, routing
│   └── [x] internal/provider/**
│       ├── [x] internal/provider/registry/  providers, profiles, auth types (defaults plus overlay)
│       ├── [x] internal/provider/auth/  credential acquisition, token cache, session tokens
│       ├── [x] internal/provider/inventory/  login state, served models, what is reachable now
│       ├── [x] internal/provider/routing/  models, table, quota, slots, classify, pick
│       ├── [x] internal/provider/databricks/  Databricks workspace profiles, checks, OAuth/SP login, tokens, and transfer
│       ├── [x] internal/provider/routing/classify/
│       ├── [x] internal/provider/routing/models/
│       ├── [x] internal/provider/routing/pick/
│       ├── [x] internal/provider/routing/quota/
│       ├── [x] internal/provider/routing/slots/
│       └── [x] internal/provider/routing/table/
├── proxy  rank 5  the model router: msg, dialect, upstream, ladder, builtin, team, session, daemon
│   └── [x] internal/proxy/**
│       ├── [x] internal/proxy/msg/  neutral message model
│       ├── [x] internal/proxy/dialect/  one codec per wire: anthropic, openai, responses, gemini
│       ├── [x] internal/proxy/upstream/  caller, error classifier
│       ├── [x] internal/proxy/ladder/  tries across hops
│       ├── [x] internal/proxy/builtin/  tools the proxy runs itself
│       ├── [x] internal/proxy/session/  per-session proxy state and conversation tracking
│       ├── [x] internal/proxy/team/  multi-agent team routing and shared proxy context
│       ├── [x] internal/proxy/daemon/  the loopback listener and its lifecycle
│       ├── [x] internal/proxy/dialect/anthropic/
│       ├── [x] internal/proxy/dialect/gemini/
│       ├── [x] internal/proxy/dialect/internal/shared/
│       ├── [x] internal/proxy/dialect/openai/
│       └── [x] internal/proxy/dialect/responses/
├── tools  rank 6  what agents and the harness use: analyze, codegraph, ctxstore, toolset, vendorcfg, shellwrap, skilldoc, instruction, mcp, web, browser, pki; bank; dbsqlx
│   ├── [x] internal/tools/*/**
│   │   ├── [x] internal/tools/analyze/  static AST, Go, and repository structural analyzers
│   │   ├── [x] internal/tools/codegraph/  index, sync, queries, split, chunks
│   │   ├── [x] internal/tools/ctxstore/  off-context external-content FTS5 (Porter + Trigram RRF) chunker, JIT indexer, and bounded runner
│   │   ├── [x] internal/tools/codegraph/extract/  one extractor per language
│   │   ├── [x] internal/tools/codegraph/layers/  rule file, check, tree and Mermaid rendering
│   │   ├── [x] internal/tools/codegraph/serve/  MCP server over the query type
│   │   ├── [x] internal/tools/toolset/  the capability list: defaults plus overlay, replace by id
│   │   ├── [x] internal/tools/vendorcfg/  neutral Config, one codec per vendor, TOML/JSON/YAML, VS Code and Desktop projections
│   │   ├── [x] internal/tools/remote/  tailscale discovery, ssh runner, egress tunnel, remote machine table
│   │   ├── [x] internal/tools/gitx/  git plumbing, worktrees, hunks, patches, CAS, queues, receipts
│   │   ├── [x] internal/tools/shellwrap/  rewrite rules, decisions, the PATH shim
│   │   ├── [x] internal/tools/skilldoc/  parse and validate SKILL.md, stage blocks, scenarios, lifecycle
│   │   ├── [x] internal/tools/instruction/  rows, sections, selection, per-vendor bundle
│   │   ├── [x] internal/tools/mcp/  MCP servers and clients
│   │   ├── [x] internal/tools/web/  search and fetch
│   │   ├── [x] internal/tools/browser/  browser detection, setup, device hosts, WSL bridge
│   │   ├── [x] internal/tools/pki/  corporate CA bundle and egress TLS config
│   │   ├── [x] internal/tools/shellwrap/rulegen/
│   │   ├── [x] internal/tools/shellwrap/shim/
│   │   ├── [x] internal/tools/vendorcfg/desktop/
│   │   ├── [x] internal/tools/vendorcfg/t3/
│   │   └── [x] internal/tools/vendorcfg/vscode/
│   ├── [x] internal/bank/**
│   │   └── [x] internal/bank/  the code behind top-level memory/: notes, index, recall, jobs
│   └── [x] internal/dbsqlx/**
│       └── [x] internal/dbsqlx/  unified memory DB backends (sqlite, chromem, pgvector, memory) and vector embedders
├── driver  rank 7  unified Driver interface + one per vendor CLI or server
│   └── [x] internal/driver/*/**
│       ├── [x] internal/driver/claude/
│       ├── [x] internal/driver/codex/
│       ├── [x] internal/driver/copilot/
│       ├── [x] internal/driver/gemini/
│       ├── [x] internal/driver/opencode/
│       ├── [x] internal/driver/pi/
│       └── [x] internal/driver/registry/
├── workflow  rank 8  typed workflow engine, DAG/loop/fan-out/stream execution, and step pattern runners
│   └── [x] internal/workflow/**
│       └── [x] internal/workflow/
├── dispatch  rank 9  one dispatch and its isolated domain packages: launch, exec, tree, live, contract, codemode, coord, lane, plan, review, eval
│   └── [x] internal/dispatch/*/**
│       ├── [x] internal/dispatch/launch/  child environment and launch target builder
│       ├── [x] internal/dispatch/exec/  supervised hop execution, retries, answer extraction
│       ├── [x] internal/dispatch/tree/  dispatch parent-child lineage tree
│       ├── [x] internal/dispatch/live/  held live agent socket registry and steering
│       ├── [x] internal/dispatch/contract/  file-ownership contract lifecycle and verification
│       ├── [x] internal/dispatch/codemode/  CodeMode script execution, progressive-disclosure MCP hub, slice cache, and loopback RPC bridge
│       ├── [x] internal/dispatch/coord/  cross-dispatch claims, messages, heartbeats, and failure coordination
│       ├── [x] internal/dispatch/lane/  worktree lane CRUD, readiness gates, speculative merge train, and sweep
│       ├── [x] internal/dispatch/plan/  plan parsing, lint, backlog, ticking, archiving, and ready frontier
│       ├── [x] internal/dispatch/review/  multi-reviewer diff slicing, preflight, Jev triage, and finding settlement
│       └── [x] internal/dispatch/eval/  skill scenario evaluation, baseline diffing, and workflow memory setup
├── hooks  rank 10  hook core, modules (rewrite, guide, remember, spawn, quality, claims, mask) and the scan gate; no new restriction hooks
│   └── [x] internal/hooks/**
│       ├── [x] internal/hooks/claims/
│       ├── [x] internal/hooks/engine/
│       ├── [x] internal/hooks/guide/
│       ├── [x] internal/hooks/hold/
│       ├── [x] internal/hooks/mask/
│       ├── [x] internal/hooks/quality/
│       ├── [x] internal/hooks/remember/
│       ├── [x] internal/hooks/rewrite/
│       ├── [x] internal/hooks/scan/
│       └── [x] internal/hooks/spawn/
├── ops  rank 11  doctor, setup, configure, install, migrate, usage reports, statusline, and paired devices
│   └── [x] internal/ops/*/**
│       ├── [x] internal/ops/configure/
│       ├── [x] internal/ops/devices/
│       ├── [x] internal/ops/docsweep/
│       ├── [x] internal/ops/doctor/
│       ├── [x] internal/ops/install/
│       ├── [x] internal/ops/migrate/
│       ├── [x] internal/ops/statusline/
│       ├── [x] internal/ops/templates/
│       └── [x] internal/ops/usage/
├── cli  rank 12  verb table, flag parsing, interactive menu and TUI; the verb kit, TUI, and the gateway, dbx and agents verb packages
│   ├── [x] internal/cli/**
│   │   └── [x] internal/cli/
│   ├── [x] internal/verb/**
│   │   └── [x] internal/verb/
│   ├── [x] internal/tui/**
│   │   └── [x] internal/tui/
│   ├── [x] internal/gateway/**
│   │   └── [x] internal/gateway/
│   ├── [x] internal/agents/**
│   │   └── [x] internal/agents/
│   └── [x] internal/dbx/**
│       └── [x] internal/dbx/
├── main  rank 13  full CLI func main only
│   └── [x] cmd/claude-code/**
│       └── [x] cmd/claude-code/
└── main-slim  rank 13  slim standalone binaries (.hookd <= 27 MiB, .rtkwrap < 5 ms) that never link cli or vendor SDKs
    ├── [x] cmd/hookd/**
    │   └── [x] cmd/hookd/
    └── [x] cmd/rtkwrap/**
        └── [x] cmd/rtkwrap/
```

```mermaid
flowchart TB
  L_main_slim["13 main-slim ✔<br/>cmd/hookd · cmd/rtkwrap"]
  L_main["13 main ✔<br/>cmd/claude-code"]
  L_cli["12 cli ✔<br/>internal/cli · internal/verb · internal/tui · internal/gateway · internal/agents · internal/dbx"]
  L_ops["11 ops ✔<br/>internal/ops"]
  L_hooks["10 hooks ✔<br/>internal/hooks"]
  L_dispatch["9 dispatch ✔<br/>internal/dispatch"]
  L_workflow["8 workflow ✔<br/>internal/workflow"]
  L_driver["7 driver ✔<br/>internal/driver"]
  L_tools["6 tools ✔<br/>internal/tools · internal/bank · internal/dbsqlx"]
  L_proxy["5 proxy ✔<br/>internal/proxy"]
  L_provider["4 provider ✔<br/>internal/provider"]
  L_observe["3 observe ✔<br/>internal/observe"]
  L_store["2 store ✔<br/>internal/store"]
  L_core["1 core ✔<br/>internal/core"]
  L_platform["0 platform ✔<br/>internal/platform · internal/assets"]
  L_main_slim -->|13| L_hooks
  L_main_slim -->|2| L_tools
  L_main_slim -->|2| L_observe
  L_main_slim -->|5| L_core
  L_main_slim -->|5| L_platform
  L_main -->|1| L_cli
  L_cli -->|28| L_ops
  L_cli -->|15| L_hooks
  L_cli -->|93| L_dispatch
  L_cli -->|14| L_workflow
  L_cli -->|28| L_driver
  L_cli -->|91| L_tools
  L_cli -->|22| L_proxy
  L_cli -->|116| L_provider
  L_cli -->|5| L_observe
  L_cli -->|31| L_store
  L_cli -->|226| L_core
  L_cli -->|220| L_platform
  L_ops -->|3| L_hooks
  L_ops -->|5| L_dispatch
  L_ops -->|4| L_workflow
  L_ops -->|1| L_driver
  L_ops -->|35| L_tools
  L_ops -->|1| L_proxy
  L_ops -->|19| L_provider
  L_ops -->|10| L_observe
  L_ops -->|19| L_store
  L_ops -->|63| L_core
  L_ops -->|95| L_platform
  L_hooks -->|2| L_dispatch
  L_hooks -->|32| L_tools
  L_hooks -->|1| L_provider
  L_hooks -->|1| L_observe
  L_hooks -->|4| L_store
  L_hooks -->|86| L_core
  L_hooks -->|82| L_platform
  L_dispatch -->|17| L_workflow
  L_dispatch -->|63| L_tools
  L_dispatch -->|3| L_proxy
  L_dispatch -->|4| L_provider
  L_dispatch -->|6| L_store
  L_dispatch -->|209| L_core
  L_dispatch -->|107| L_platform
  L_workflow -->|15| L_tools
  L_workflow -->|2| L_observe
  L_workflow -->|2| L_store
  L_workflow -->|62| L_core
  L_workflow -->|23| L_platform
  L_driver -->|4| L_tools
  L_driver -->|2| L_store
  L_driver -->|91| L_core
  L_driver -->|51| L_platform
  L_tools -->|6| L_provider
  L_tools -->|20| L_store
  L_tools -->|139| L_core
  L_tools -->|165| L_platform
  L_proxy -->|7| L_provider
  L_proxy -->|93| L_core
  L_proxy -->|17| L_platform
  L_provider -->|8| L_store
  L_provider -->|84| L_core
  L_provider -->|32| L_platform
  L_observe -->|1| L_store
  L_observe -->|24| L_core
  L_observe -->|10| L_platform
  L_store -->|14| L_core
  L_store -->|8| L_platform
  L_core -->|1| L_platform
```

<!-- graph:structure:end -->
