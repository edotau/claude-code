# Directory structure

Date: 2026-12-04. Status: approved (owner, 2026-12-04). The tree and the diagram below go into the repository's root
`README.md` before any code, and the codegraph tool regenerates them from the real tree afterwards.

Base: section 2 of [2026-12-04-codegraph.md](2026-12-04-codegraph.md). This file adds the packages the seven
catalogs name and places each on a rank.

## Rule

- A package may import only packages of a lower rank. Packages of the same rank do not import each other unless the
  layer rule file (`layers.toml`) lists the pair.
- `platform` uses the standard library only. `core` holds types and interfaces only: no I/O, no logic beyond validation.
- Third-party libraries are allowed from rank 2 upward.
- `[1]` marks what exists after the first feature (codegraph).

## Tree

```text
claude-code/
├── README.md            [1]  this structure, as tree and diagram
├── AGENTS.md  CLAUDE.md [1]  short index; grows as features land
├── Makefile             [1]  build, install, vet, plans check
├── layers.toml          [1]  the rank of each directory; read by codegraph
├── go.mod               [1]
├── cmd/
│   ├── claude-code/     [1]  rank 13  main only (reach: next-lower -> cli)
│   ├── harness-hook/         rank 13  slim hook binary (.hookd; links hooks, never cli/SDKs; <= 27 MiB)
│   └── rtkwrap/              rank 13  tiny PATH shim (.rtkwrap; links platform + tools/shellwrap/shim only)
├── internal/
│   ├── platform/                  rank 0   helpers, standard library only
│   │   ├── fsx/         [1]  atomic write, canonical path, tree walk
│   │   ├── paths/       [1]  config/state/repo paths, single PLANS_DIR and PLAN_DRAFTS_DIR resolver
│   │   ├── proc/        [1]  processes, process groups, peer uid, start time, env scrub
│   │   ├── textx/            text, frontmatter, tokenising, wrapping, secret-safe print
│   │   ├── ansi/             ANSI codes, tables, themes (rank 0 so lower layers never import cli)
│   │   ├── parallel/         bounded worker pool (Wave-1 hub in the old tree)
│   │   ├── httpx/            shared HTTP client helpers and timeouts
│   │   ├── redact/           secret masking and redaction writers
│   │   ├── shell/            command lexer and word sets
│   │   └── host/             clipboard, launchd plist helpers (OS-specific, stdlib only)
│   ├── assets/               rank 0   embedded data (defaults, templates, rule files)
│   ├── core/                 rank 1   types and interfaces only
│   │   ├── graph/       [1]  node, edge, layer, violation, query types
│   │   ├── ids/              every named id type and its format
│   │   ├── status/           one status vocabulary per kind
│   │   ├── route/            Resolved route, wire, runner, tier, pool, fallback
│   │   ├── meter/            Usage, Spend, Limit, Budget, Context
│   │   ├── orch/             Run, Order, Stage, Step, Trace, Handback, Gate, Check
│   │   ├── reach/            Reach, LoginState, RouteState, Inventory, Exposure
│   │   ├── capability/       Capability, Kind, Access, ToolSpec
│   │   ├── memo/             Entry, Note, LinkRef, Op, Batch, recall request and result
│   │   ├── event/            stream event, envelope, hook input and decision types
│   │   ├── servers/          ServerSpec, ServerRuntime, Endpoint, Lease (shared by proxy, driver, ops, net)
│   │   └── loss/             what a translation or a codec could not carry
│   ├── store/                rank 2   persistence
│   │   ├── sqlite/      [1]  the one database helper
│   │   ├── statefile/        versioned JSON and JSONL state files, schema registry
│   │   ├── vault/            sealed secrets, overlays, agent records
│   │   └── ledger/           usage rows, holds, import cursors
│   ├── observe/              rank 3   measuring, never deciding
│   │   ├── telemetry/        hook and dispatch timings
│   │   ├── price/            price rows, lookup, cost
│   │   ├── budget/           reads limits from their homes and evaluates them
│   │   ├── usageimport/      one normaliser per vendor transcript, plus the wire one
│   │   └── audit/
│   ├── provider/             rank 4   who can be reached, and how
│   │   ├── registry/         providers, profiles, auth types (defaults plus overlay)
│   │   ├── auth/             credential acquisition, token cache, session tokens
│   │   ├── inventory/        login state, served models, what is reachable now
│   │   └── routing/          models, table, quota, slots, classify, pick (the route plan)
│   ├── proxy/                rank 5   the model router
│   │   ├── msg/              neutral message model
│   │   ├── dialect/          one codec per wire: anthropic, openai, responses, gemini
│   │   ├── upstream/         caller, error classifier
│   │   ├── ladder/           tries across hops
│   │   ├── builtin/          tools the proxy runs itself (search)
│   │   ├── team/  session/   scopes and session tokens
│   │   └── daemon/           the loopback listener and its lifecycle
│   ├── tools/                rank 6   what agents and the harness use
│   │   ├── codegraph/   [1]  extract, layers, serve
│   │   ├── toolset/          the capability list: defaults plus overlay, replace by id
│   │   ├── vendorcfg/        neutral Config, one codec per vendor, TOML/JSON/YAML
│   │   ├── shellwrap/        rewrite rules, decisions, the PATH shim
│   │   ├── skilldoc/         parse and validate SKILL.md, stage blocks, scenarios, lifecycle
│   │   ├── instruction/      rows, sections, selection, per-vendor bundle
│   │   ├── mcp/              MCP servers and clients
│   │   ├── web/              search and fetch
│   │   ├── browser/          browser detection, setup, device hosts, WSL bridge
│   │   └── pki/              corporate CA bundle and egress TLS config
│   ├── bank/                 rank 6   the code behind top-level memory/: notes, index, recall, jobs
│   ├── driver/               rank 7   unified Driver interface + one per vendor CLI or server
│   │   ├── claude/  codex/  copilot/  gemini/  opencode/  pi/
│   ├── dispatch/             rank 8   one dispatch: child environment, launch, live socket, takeover, envelope, contract, tree
│   ├── flow/                 rank 9   orders, stages, gates, plans, lanes (worktree, seed, pool, train, sweep), review loop, bench
│   ├── hooks/                rank 10  hook core and modules (rewrite, guide, remember, spawn, filing, claims, mask); no safety gate
│   ├── ops/                  rank 11  doctor, setup, configure, install, usage reports, statusline, vscode, desktop, databricks, remote
│   ├── pair/                 rank 11  pairing listener, devices (nice to have)
│   └── cli/             [1]  rank 12  verb table, flag parsing, interactive menu and TUI only
├── agents/                   agent definitions (prompts)
├── rules/                    rules (prompts)
├── skills/                   skills; a workflow skill carries typed stage blocks
├── commands/                 slash-command launchers
├── mods/                     TypeScript agent extensions (agents-band, agents-chat, codemode, dispatch-spawn, slash-usage)
├── container/                Dockerfile and nested container entrypoint scripts
├── docs/                     reference docs and templates
├── plans/                    design records, dated names, README index
├── memory/                   the memory notes, in Claude Code's native memory layout (MEMORY.md plus one file per note)
└── state/                    untracked: databases, state files, logs, plan-mode and leaf drafts
```

## Layers

```mermaid
flowchart BT
  platform["0 platform, assets"] --> core["1 core"]
  core --> store["2 store"]
  store --> observe["3 observe"]
  observe --> provider["4 provider"]
  provider --> proxy["5 proxy"]
  proxy --> tools["6 tools, bank"]
  tools --> driver["7 driver"]
  driver --> dispatch["8 dispatch"]
  dispatch --> flow["9 flow"]
  flow --> hooks["10 hooks"]
  hooks --> ops["11 ops, pair"]
  ops --> cli["12 cli"]
  cli --> cmd["13 cmd"]
```

An arrow points from a layer to the layers that may import it; any higher layer may import any lower one, not only
its neighbour.

## Why the order is what it is

| Ordering | Reason |
| --- | --- |
| `observe` above `store` | budgets and usage import read the ledger |
| `provider` below `proxy` | the proxy adds upstream authentication from provider credentials and asks routing for the plan |
| `tools` and `bank` below `driver` | each driver renders vendor files through `vendorcfg`, `toolset` and `instruction` |
| `dispatch` above `driver` | a dispatch picks a driver and builds the child environment from the route and capabilities |
| `flow` below `hooks` | hook handlers call plan-task claims and the land queue |
| `cli` near the top, holding no logic | the old root CLI package imported 84 others and carried logic |
| `ansi` and `textx` at rank 0 (`platform`) | the old tree had 47 upward imports into `cli/ui/` (`helptext` 116 callers, `ansi` 30 callers); keeping pure terminal formatting at rank 0 removes that entire class of violation |
| `opencode` warm server pool at rank 7 (`driver/opencode`), never rank 5 (`proxy`) | codegraph showed `driver/opencode <-> proxy/server` as the #2 co-change pair (weight 19); keeping the pool at rank 7 prevents a downward `proxy -> driver` inversion |
| slim binaries (`cmd/harness-hook`, `cmd/rtkwrap`) beside `cmd/claude-code` | 3 binaries approved (owner, 2026-12-04): hook (`.hookd` <= 27 MiB) and PATH shim (`.rtkwrap` < 5 ms) stay slim; `cmd/goanalyze` is dropped and Go complexity/comment checks fold into `graph check` |

## Where each catalog's packages went

| Catalog | Its packages | Placed at |
| --- | --- | --- |
| Codegraph | `core/graph`, `tools/codegraph` | as named |
| Orchestration | `orch` types; runner, plans, lanes, review | `core/subagents`; `dispatch/`, `flow/` |
| Workflows | skill document, stage block, scenarios, lifecycle | `tools/skilldoc`; executed by `flow/` |
| Access | reach, inventory, credentials, capability, vendor config | `core/reach`, `core/capability`; `provider/{registry,auth,inventory}`, `store/vault`; `tools/{toolset,vendorcfg}` |
| Proxy and router | `route`, `routing/*`, `proxy/*`, `loss` | `core/route`, `core/loss`; `provider/routing`; `proxy/*` |
| Usage and budgets | `meter`, `price`, `ledger`, `budget`, `usageimport`, `usage` | `core/meter`; `store/ledger`; `observe/{price,budget,usageimport}`; `ops/` for the verb |
| rtk, skills, index | `shell`, `shellwrap`, `skilldoc`, `instruction`, two hook modules | `platform/shell`; `tools/{shellwrap,skilldoc,instruction}`; `hooks/` |
| Memory and hooks | memory types, store, recall, jobs; hook core and modules | `core/memo`, `core/event`; `bank/`; `hooks/` |
| Network | pair listener, devices, servers | `pair/` (nice to have) |

## Open points

- **`bank` and `tools/codegraph` share a rank.** The integration design (notes as graph nodes, recall scoped by the
  code in play) decides whether `bank` moves above `tools`, or both sit under one directory.
- **The notes directory is `memory/`, not `brain/` (owner, 2026-12-04: "use memory so we can easily use native
  memory claude code").** It follows Claude Code's native memory layout so the native loader reads it without
  translation: a `MEMORY.md` index of one-line pointers, and one file per note with frontmatter (`name`,
  `description`, `metadata.type`) and `[[name]]` links. Claude Code looks for its memory under its own per-project
  folder, so that folder is pointed at this directory (the old harness does the same with a link to its shared
  bank). Ideas taken from the brain (principles, reflect, meditate, ruminate, the index kept by a hook) are applied
  to this directory; its file format and its name are not. Top-level `memory/` is data; `internal/bank/` is the Go
  package that reads and writes it.
- **Still open:** whether `memory/` is tracked with the code or left untracked, and whether it is per repository or
  shared across workspaces as today. The integration design proposes; the old behaviour is one shared bank outside
  the repositories.
- **Whether the layer check ever stops a build** is the owner's decision; as designed it only reports.
- **`pair/` shares a rank with `ops/`** and is only created if pairing is built.
- The placement of the catalogs' packages is the main session's; each catalog proposed its own names, and a few
  differ. In particular the catalogs use `platform/...` in the old harness's broad sense (for example
  `platform/vendorcfg`, `platform/skilldoc`, `platform/orch`); in this tree `platform/` is only the rank-0
  standard-library helpers, and those packages sit under `core/` or `tools/`. The merge applies this tree's names to
  the catalogs.
- **No top-level drafts directory (owner, 2026-12-04).** Drafts go under `state/` (default `state/drafts/`), which
  is already untracked; the location is still set by the one plans resolver and its environment variable.
- **Name of rank 0.** `platform` (owner, 2026-12-04), replacing the working name `kit`.
- **No name is used twice (owner, 2026-12-04).** A directory name appears once in the tree, and no package takes a
  standard-library name. Renamed in this pass: `run` to `dispatch`, `tool` to `tools`, `proxy/tools` to
  `proxy/builtin`, `proxy/server` to `proxy/daemon` (against `core/servers`), `tool/capability` to `tools/toolset`
  (against `core/capability`), `provider/reach` to `provider/inventory` (against `core/reach`), `internal/memory` to
  `internal/bank` (against top-level `memory/`), `platform/os` to `platform/host`, `net` to `pair`, and the hook
  modules `shell`, `guidance`, `memory`, `dispatch`, `docs`, `worktree` to `rewrite`, `guide`, `remember`, `spawn`,
  `filing`, `claims`. The same holds for file names: no file is named after its own directory or a sibling package.
- **No safety gate (owner, 2026-12-04).** `hooks/` has no `safety` module; see the rulings.
- **One name: `vault` (owner asked for one, 2026-12-04).** `store/vault` is the only directory named for this. The
  hook module that masks values in output is `mask` (it was `secrets`), built on `platform/redact`. See the rulings.
