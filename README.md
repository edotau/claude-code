# claude-code

Ground-up rebuild of the `claude-code` multi-agent harness (`github.com/edotau/claude-code`): three Go binaries
(`claude-code`, `.hookd` <= 27 MiB, `.rtkwrap` < 5 ms) across 14 strict downward layers (`0 platform` .. `13 cmd`),
a unified codegraph and shared `memory/` bank, provider routing and loopback proxy, multi-CLI drivers, parallel
worktree lanes, and prompt assets.

## Status

Layout record only (Feature 0 committed; Feature 1 `codegraph` next). Zero `.go` files exist in this commit.

## Structure

<!-- graph:structure:begin rules=d4804a2af7ab tree=e3b0c44298fc -->
```text
claude-code/
├── README.md                 this structure, as tree and diagram
├── AGENTS.md  CLAUDE.md      short index; grows as features land
├── Makefile                  build, vet, structure, plans-check
├── layers.toml               the rank of each directory; read by codegraph
├── go.mod
├── cmd/
│   ├── claude-code/          rank 13  main only (reach: next-lower -> cli)
│   ├── harness-hook/         rank 13  slim hook binary (.hookd; links hooks, never cli/SDKs; <= 27 MiB)
│   └── rtkwrap/              rank 13  tiny PATH shim (.rtkwrap; links platform + tools/shellwrap/shim only)
├── internal/
│   ├── platform/             rank 0   helpers, standard library only
│   │   ├── fsx/              atomic write, canonical path, tree walk
│   │   ├── paths/            config/state/repo paths, single PLANS_DIR and PLAN_DRAFTS_DIR resolver
│   │   ├── proc/             processes, process groups, peer uid, start time, env scrub
│   │   ├── textx/            text, frontmatter, tokenising, wrapping, secret-safe print
│   │   ├── ansi/             ANSI codes, tables, themes (rank 0 so lower layers never import cli)
│   │   ├── parallel/         bounded worker pool
│   │   ├── httpx/            shared HTTP client helpers and timeouts
│   │   ├── redact/           secret masking and redaction writers
│   │   ├── shell/            command lexer and word sets
│   │   └── host/             clipboard, launchd plist helpers (OS-specific, stdlib only)
│   ├── assets/               rank 0   embedded data (defaults, templates, rule files)
│   ├── core/                 rank 1   types and interfaces only; standard library only
│   │   ├── graph/            node, edge, layer, violation, query types
│   │   ├── ids/              every named id type and its format
│   │   ├── status/           one status vocabulary per kind
│   │   ├── route/            Resolved route, wire, runner, tier, pool, fallback
│   │   ├── meter/            Usage, Spend, Limit, Budget, Context
│   │   ├── orch/             Run, Order, Stage, Step, Trace, Handback, Gate, Check
│   │   ├── reach/            Reach, LoginState, RouteState, Inventory, Exposure
│   │   ├── capability/       Capability, Kind, Access, ToolSpec
│   │   ├── memo/             Entry, Note, LinkRef, Op, Batch, recall request and result
│   │   ├── event/            stream event, envelope, hook input and decision types
│   │   ├── servers/          ServerSpec, ServerRuntime, Endpoint, Lease
│   │   └── loss/             what a translation or a codec could not carry
│   ├── store/                rank 2   persistence primitives
│   │   ├── sqlite/           the one database helper
│   │   ├── statefile/        versioned JSON and JSONL state files, schema registry
│   │   ├── vault/            sealed secrets, overlays, agent records
│   │   └── ledger/           usage rows, holds, import cursors
│   ├── observe/              rank 3   measuring, never deciding
│   │   ├── telemetry/        hook and dispatch timings
│   │   ├── price/            price rows, lookup, cost
│   │   ├── budget/           reads limits from their homes and evaluates them
│   │   ├── usageimport/      one normaliser per vendor transcript, plus the wire one
│   │   └── audit/            append-only audit log
│   ├── provider/             rank 4   who can be reached, and how
│   │   ├── registry/         providers, profiles, auth types (defaults plus overlay)
│   │   ├── auth/             credential acquisition, token cache, session tokens
│   │   ├── inventory/        login state, served models, what is reachable now
│   │   └── routing/          models, table, quota, slots, classify, pick
│   ├── proxy/                rank 5   the model router
│   │   ├── msg/              neutral message model
│   │   ├── dialect/          one codec per wire: anthropic, openai, responses, gemini
│   │   ├── upstream/         caller, error classifier
│   │   ├── ladder/           tries across hops
│   │   ├── builtin/          tools the proxy runs itself
│   │   ├── team/  session/   scopes and session tokens
│   │   └── daemon/           the loopback listener and its lifecycle
│   ├── tools/                rank 6   what agents and the harness use
│   │   ├── codegraph/        extract, layers, serve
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
│   │   └── claude/  codex/  copilot/  gemini/  opencode/  pi/
│   ├── dispatch/             rank 8   one dispatch: child env, launch, live socket, takeover, envelope, contract, tree
│   ├── flow/                 rank 9   orders, stages, gates, plans, lanes, merge train, review loop
│   ├── hooks/                rank 10  hook core and modules (rewrite, guide, remember, spawn, filing, claims, mask); no safety gate
│   ├── ops/                  rank 11  doctor, setup, configure, install, usage reports, statusline, vscode, desktop, databricks, remote
│   ├── pair/                 rank 11  pairing listener, devices (nice to have)
│   └── cli/                  rank 12  verb table, flag parsing, interactive menu and TUI only
├── agents/                   agent definitions (prompts)
├── rules/                    rules (prompts)
├── skills/                   skills; a workflow skill carries typed stage blocks
├── commands/                 slash-command launchers
├── mods/                     TypeScript agent extensions
├── container/                Dockerfile and nested container entrypoint scripts
├── docs/                     reference docs and templates
├── plans/                    design records, dated names, README index
├── memory/                   shared memory notes in Claude Code native layout (MEMORY.md plus one file per note)
└── state/                    untracked: databases, state files, logs, plan-mode and leaf drafts
```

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
<!-- graph:structure:end -->

## Layer rules

Machine-readable rules live in [layers.toml](layers.toml) and match
[plans/2026-12-04-directory-structure.md](plans/2026-12-04-directory-structure.md):

- Imports go strictly downward (`higher rank -> lower rank`); same-rank directories are isolated unless `within = "free"` (`core`).
- `platform` (rank 0) and `core` (rank 1) use the Go standard library only; `core` holds types and interfaces only.
- Third-party modules are allowed from rank 2 (`store`) upward.
- Three binaries share rank 13: `cmd/claude-code` (`reach = "next-lower"` -> `cli`), `cmd/harness-hook` (<= 27 MiB), and `cmd/rtkwrap` (< 5 ms).
- No duplicate directory or file names; no stdlib-colliding package names; explicit constructor wiring only (no blank imports).
- `claude-code graph check` reports violations, folded Go complexity/comment checks, and local blank imports without blocking builds (R40).

## Build and run

```bash
make build            # compile present binaries under bin/
make vet              # go vet ./...
make structure        # regenerate the Structure section from layers.toml and the tree
make structure-check  # check README.md structure drift
make graph-check      # report layer and quality findings (report only)
make plans-check      # report plans/ naming or index mismatches (exits 0)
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
| `plans/` | 2026-12-04 | Approved design records and handoff plan |
