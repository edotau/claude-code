# claude-code

Ground-up rebuild of the `claude-code` multi-agent harness (`github.com/edotau/claude-code`): three Go binaries
(`claude-code`, `.hookd` <= 27 MiB, `.rtkwrap` < 5 ms) across 14 strict downward layers (`0 platform` .. `13 cmd`),
a unified codegraph and shared `memory/` bank, provider routing and loopback proxy, multi-CLI drivers, parallel
worktree lanes, and prompt assets.

## Status

Features 0–11 built and live-verified across all 14 layers (`0 platform` .. `13 cmd`) and all 3 binaries
(`bin/claude-code`, `bin/.hookd` 16.5 MiB <= 27 MiB, `bin/.rtkwrap` 2.7 MiB). Zero test files while awaiting owner
sign-off to begin test suites.

## Structure

<!-- graph:structure:begin rules=f1b03ebe04e0 tree=0b7b630a0cb7 -->
```text
layers.toml (lowest rank first; [x] = holds code)
├── platform  rank 0  helpers and embedded data; standard library only; no internal imports
│   ├── [x] internal/platform/**
│   │   ├── [x] internal/platform/fsx/  atomic write, canonical path, tree walk
│   │   ├── [x] internal/platform/paths/  config/state/repo paths, single PLANS_DIR and PLAN_DRAFTS_DIR resolver
│   │   ├── [x] internal/platform/proc/  processes, process groups, peer uid, start time, env scrub
│   │   ├── [x] internal/platform/textx/  text, frontmatter, tokenising, wrapping, secret-safe print
│   │   ├── [x] internal/platform/ansi/  ANSI codes, tables, themes (rank 0 so lower layers never import cli)
│   │   ├── [x] internal/platform/parallel/  bounded worker pool
│   │   ├── [x] internal/platform/httpx/  shared HTTP client helpers and timeouts
│   │   ├── [x] internal/platform/redact/  secret masking and redaction writers
│   │   ├── [x] internal/platform/shell/  command lexer and word sets
│   │   └── [x] internal/platform/host/  clipboard, launchd plist helpers (OS-specific, stdlib only)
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
│       ├── [x] internal/core/servers/  ServerSpec, ServerRuntime, Endpoint, Lease
│       └── [x] internal/core/loss/  what a translation or a codec could not carry
├── store  rank 2  persistence primitives: sqlite, statefile, vault, ledger
│   └── [x] internal/store/**
│       ├── [x] internal/store/sqlite/  the one database helper
│       ├── [x] internal/store/statefile/  versioned JSON and JSONL state files, schema registry
│       ├── [x] internal/store/vault/  sealed secrets, overlays, agent records
│       └── [x] internal/store/ledger/  usage rows, holds, import cursors
├── observe  rank 3  measuring, never deciding: telemetry, price, budget, usageimport, audit
│   └── [x] internal/observe/**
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
│       ├── [x] internal/proxy/daemon/  the loopback listener and its lifecycle
│       ├── [x] internal/proxy/dialect/anthropic/
│       ├── [x] internal/proxy/dialect/gemini/
│       ├── [x] internal/proxy/dialect/internal/shared/
│       ├── [x] internal/proxy/dialect/openai/
│       ├── [x] internal/proxy/dialect/responses/
│       ├── [x] internal/proxy/session/
│       └── [x] internal/proxy/team/
├── tools  rank 6  what agents and the harness use: codegraph, toolset, vendorcfg, shellwrap, skilldoc, instruction, mcp, web, browser, pki; bank; dbsqlx
│   ├── [x] internal/tools/*/**
│   │   ├── [x] internal/tools/codegraph/  index, sync, queries, split, chunks
│   │   ├── [x] internal/tools/codegraph/extract/  one extractor per language
│   │   ├── [x] internal/tools/codegraph/layers/  rule file, check, tree and Mermaid rendering
│   │   ├── [x] internal/tools/codegraph/serve/  MCP server over the query type
│   │   ├── [x] internal/tools/toolset/  the capability list: defaults plus overlay, replace by id
│   │   ├── [x] internal/tools/vendorcfg/  neutral Config, one codec per vendor, TOML/JSON/YAML
│   │   ├── [x] internal/tools/shellwrap/  rewrite rules, decisions, the PATH shim
│   │   ├── [x] internal/tools/skilldoc/  parse and validate SKILL.md, stage blocks, scenarios, lifecycle
│   │   ├── [x] internal/tools/instruction/  rows, sections, selection, per-vendor bundle
│   │   ├── [x] internal/tools/mcp/  MCP servers and clients
│   │   ├── [x] internal/tools/web/  search and fetch
│   │   ├── [x] internal/tools/browser/  browser detection, setup, device hosts, WSL bridge
│   │   ├── [x] internal/tools/pki/  corporate CA bundle and egress TLS config
│   │   ├── [x] internal/tools/analyze/
│   │   ├── [x] internal/tools/shellwrap/rulegen/
│   │   └── [x] internal/tools/shellwrap/shim/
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
├── dispatch  rank 8  one dispatch: child environment, launch, live socket, takeover, envelope, contract, tree
│   └── [x] internal/dispatch/**
│       ├── [x] internal/dispatch/contract/
│       ├── [x] internal/dispatch/exec/
│       ├── [x] internal/dispatch/launch/
│       ├── [x] internal/dispatch/live/
│       └── [x] internal/dispatch/tree/
├── flow  rank 9  orders, stages, gates, plans, lanes, merge train, review loop
│   └── [x] internal/flow/**
│       ├── [x] internal/flow/coord/
│       ├── [x] internal/flow/lane/gate/
│       ├── [x] internal/flow/lane/gitx/
│       ├── [x] internal/flow/lane/manager/
│       ├── [x] internal/flow/lane/pool/
│       ├── [x] internal/flow/lane/refs/
│       ├── [x] internal/flow/lane/seed/
│       ├── [x] internal/flow/lane/sweep/
│       ├── [x] internal/flow/lane/train/
│       ├── [x] internal/flow/order/
│       ├── [x] internal/flow/plan/
│       ├── [x] internal/flow/review/diff/
│       ├── [x] internal/flow/review/loop/
│       └── [x] internal/flow/workflow/
├── hooks  rank 10  hook core and modules (rewrite, guide, remember, spawn, filing, claims, mask); no safety gate
│   └── [x] internal/hooks/**
│       ├── [x] internal/hooks/claims/
│       ├── [x] internal/hooks/engine/
│       ├── [x] internal/hooks/filing/
│       ├── [x] internal/hooks/guide/
│       ├── [x] internal/hooks/mask/
│       ├── [x] internal/hooks/remember/
│       ├── [x] internal/hooks/rewrite/
│       └── [x] internal/hooks/spawn/
├── ops  rank 11  doctor, setup, configure, install, usage reports, statusline, editor sync; remote devices (nice to have)
│   └── [x] internal/ops/**
│       ├── [x] internal/ops/configure/
│       ├── [x] internal/ops/databricks/
│       ├── [x] internal/ops/desktop/
│       ├── [x] internal/ops/doctor/
│       ├── [x] internal/ops/install/
│       ├── [x] internal/ops/remote/
│       ├── [x] internal/ops/remote/devices/
│       ├── [x] internal/ops/remote/devices/client/
│       ├── [x] internal/ops/remote/devices/page/
│       ├── [x] internal/ops/remote/devices/proto/
│       ├── [x] internal/ops/remote/devices/server/
│       ├── [x] internal/ops/statusline/
│       ├── [x] internal/ops/usage/
│       └── [x] internal/ops/vscode/
├── cli  rank 12  verb table, flag parsing, interactive menu and TUI only
│   └── [x] internal/cli/**
│       ├── [x] internal/cli/
│       ├── [x] internal/cli/menu/
│       └── [x] internal/cli/tui/
├── main  rank 13  full CLI func main only
│   └── [x] cmd/claude-code/**
│       └── [x] cmd/claude-code/
└── main-slim  rank 13  slim standalone binaries (.hookd <= 27 MiB, .rtkwrap < 5 ms) that never link cli or vendor SDKs
    ├── [x] cmd/harness-hook/**
    │   └── [x] cmd/harness-hook/
    └── [x] cmd/rtkwrap/**
        └── [x] cmd/rtkwrap/
```

```mermaid
flowchart TB
  L_main_slim["13 main-slim ✔<br/>cmd/harness-hook · cmd/rtkwrap"]
  L_main["13 main ✔<br/>cmd/claude-code"]
  L_cli["12 cli ✔<br/>internal/cli"]
  L_ops["11 ops ✔<br/>internal/ops"]
  L_hooks["10 hooks ✔<br/>internal/hooks"]
  L_flow["9 flow ✔<br/>internal/flow"]
  L_dispatch["8 dispatch ✔<br/>internal/dispatch"]
  L_driver["7 driver ✔<br/>internal/driver"]
  L_tools["6 tools ✔<br/>internal/tools · internal/bank · internal/dbsqlx"]
  L_proxy["5 proxy ✔<br/>internal/proxy"]
  L_provider["4 provider ✔<br/>internal/provider"]
  L_observe["3 observe ✔<br/>internal/observe"]
  L_store["2 store ✔<br/>internal/store"]
  L_core["1 core ✔<br/>internal/core"]
  L_platform["0 platform ✔<br/>internal/platform · internal/assets"]
  L_main_slim -->|9| L_hooks
  L_main_slim -->|1| L_tools
  L_main_slim -->|1| L_observe
  L_main_slim -->|2| L_core
  L_main_slim -->|1| L_platform
  L_main -->|1| L_cli
  L_cli -->|29| L_ops
  L_cli -->|26| L_flow
  L_cli -->|16| L_dispatch
  L_cli -->|12| L_driver
  L_cli -->|29| L_tools
  L_cli -->|10| L_proxy
  L_cli -->|40| L_provider
  L_cli -->|3| L_observe
  L_cli -->|11| L_store
  L_cli -->|72| L_core
  L_cli -->|75| L_platform
  L_ops -->|2| L_flow
  L_ops -->|1| L_dispatch
  L_ops -->|10| L_tools
  L_ops -->|23| L_provider
  L_ops -->|4| L_observe
  L_ops -->|8| L_store
  L_ops -->|39| L_core
  L_ops -->|40| L_platform
  L_hooks -->|3| L_flow
  L_hooks -->|7| L_tools
  L_hooks -->|1| L_observe
  L_hooks -->|26| L_core
  L_hooks -->|20| L_platform
  L_flow -->|9| L_tools
  L_flow -->|9| L_store
  L_flow -->|89| L_core
  L_flow -->|40| L_platform
  L_dispatch -->|2| L_proxy
  L_dispatch -->|2| L_provider
  L_dispatch -->|1| L_store
  L_dispatch -->|58| L_core
  L_dispatch -->|10| L_platform
  L_driver -->|64| L_core
  L_driver -->|12| L_platform
  L_tools -->|13| L_store
  L_tools -->|89| L_core
  L_tools -->|47| L_platform
  L_proxy -->|6| L_provider
  L_proxy -->|74| L_core
  L_proxy -->|9| L_platform
  L_provider -->|5| L_store
  L_provider -->|40| L_core
  L_provider -->|10| L_platform
  L_observe -->|1| L_store
  L_observe -->|19| L_core
  L_observe -->|9| L_platform
  L_store -->|7| L_core
  L_store -->|3| L_platform
```
<!-- graph:structure:end -->

## Layer rules

Machine-readable rules live in [internal/assets/layers.toml](internal/assets/layers.toml) and match
[plans/claude-code/2026-12-04-directory-structure.md](plans/claude-code/2026-12-04-directory-structure.md):

- Imports go strictly downward (`higher rank -> lower rank`); same-rank directories are isolated unless `within = "free"` (`core`).
- `platform` (rank 0) and `core` (rank 1) use the Go standard library only; `core` holds types and interfaces only.
- Third-party modules are allowed from rank 2 (`store`) upward.
- Three binaries share rank 13: `cmd/claude-code` (`reach = "next-lower"` -> `cli`), `cmd/harness-hook` (<= 27 MiB), and `cmd/rtkwrap` (< 5 ms).
- No duplicate directory or file names; no stdlib-colliding package names; explicit constructor wiring only (no blank imports).
- `claude-code graph check` reports violations, folded Go complexity/comment checks, and local blank imports without blocking builds (R40).

## Build and run

```bash
make compile          # build the three binaries under bin/ (no install)
make install          # compile, install into INSTALL_DIR, seed settings.json if absent
make lint             # check only: gofmt, vet, graph check, shell, help width, plans
make audit            # lint plus vulnerability and prompt checks
make vet              # go vet ./...
make docs             # reports generated in Go: README structure, plan index, graph findings
make docs WHAT=plan,graph             # only those kinds (structure, plan, graph)
make docs WHAT=structure FIX=1        # rewrite the Structure section from layers.toml and the tree
```

## Verification

No test files, test functions, fixtures, or test helpers are written while building a feature. Each feature is
verified with `go build ./...`, `go vet ./...`, `claude-code graph check`, and live checks on real input; tests are
considered only after the whole feature finishes and the owner approves adding them.

## What was brought over

| File | Edit-pass date | Notes |
| --- | --- | --- |
| `AGENTS.md` | 2026-12-04 | Brought over after edit pass matching greenfield `CLAUDE.md` |
| `CLAUDE.md` | 2026-12-04 | Rewritten as short greenfield index; removed test rules, safety gate, retired names, old paths |
| `Makefile` | 2026-12-04 | Rewritten for 3 binaries (dropped `goanalyze`), no test target yet, added `structure` and `plans-check` |
| `plans/claude-code/` | 2026-12-04 | Approved design records and handoff plan, filed by repository name |
