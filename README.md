# claude-code

A multi-agent harness and `~/.claude` configuration repository for
[Claude Code](https://docs.anthropic.com/en/docs/claude-code), Codex, Gemini (`agy`), GitHub Copilot, and OpenCode.
It pairs three fast Go binaries (`claude-code`, `.hookd`, `.rtkwrap`) with shared rules, skills, slash commands,
themes, VS Code extensions, and a cross-workspace memory bank.

What it adds on top of stock agent CLIs:

- **Providers, vault, and loopback proxy**: route Anthropic, Databricks, OpenAI, GitHub Copilot, Google, or custom
  endpoints using an encrypted local vault (`state/vault-v1.db`) and a loopback proxy (`127.0.0.1:18765`) with dialect
  translation, workspace account binding, and automatic failover.
- **Interactive launchers and multi-agent dispatch**: start vendor CLIs through one registry
  (`claude-code claude|codex|gemini|copilot|opencode|databricks|anthropic`), or fan out headless tasks across model
  tiers and pools (`claude-code agents dispatch`) with `pi` as a fast RPC runner.
- **Codegraph, workflows, and worktree lanes**: query repository structure and blast radius (`claude-code graph`), run
  declarative `SKILL.md` DAG workflows (`claude-code workflow`), isolate parallel edits in git worktree lanes
  (`claude-code worktree`), and run single-pass static + LLM reviews (`claude-code review`).
- **Shared memory, hooks, and statusline**: one `memory/` bank shared across workspaces with hybrid search and
  stale-citation checks, lightweight report-only hooks (`.hookd`) for output masking, guidance, shell rewriting
  (`.rtkwrap`), and recall, plus a compact statusline.
- **Editors, themes, and remote devices**: VS Code extensions for Databricks model picking and live agent views, synced
  themes across OpenCode, Copilot, Gemini, and Ghostty, and Tailscale remote execution (`--host`, `--remote`, `--peer`).

## Setup

Requires macOS or Linux (Windows via WSL), `git`, `make`, and `curl`. Go and `tsc` are installed automatically under
`~/.local` by `make bootstrap` if they are not already on `PATH`.

### Fresh machine (one-command bootstrap)

```bash
git clone https://github.com/edotau/claude-code ~/.claude
cd ~/.claude
make bootstrap
```

`make bootstrap` is idempotent and safe to re-run to repair a setup. In order, it:

1. Installs pinned Go and `tsc` if missing (`make toolchain`) and adds `~/.claude/bin` to your shell `PATH`
   (`make setup-env`).
2. Creates a local `claude-code-local` signing identity once per Mac (`make codesign-cert`) so LaunchAgents stay stable
   across rebuilds.
3. Builds and installs `bin/claude-code`, `bin/.hookd`, `bin/.rtkwrap`, and `bin/rtk`, seeds `settings.json` only if
   absent, syncs Gemini hooks, rebuilds the instruction index, and restarts the proxy if the binary changed
   (`make install`).
4. Links skills into `~/.agents/skills/` and generates `~/.gemini/GEMINI.md` (`claude-code agents sync --replace`).
5. Applies themes across OpenCode, Copilot, Gemini, and Ghostty (`claude-code configure theme --apply`), links the VS
   Code extensions (`make setup-vscode`), ensures the Codex app-server daemon is running (`make setup-codex`), and
   starts the loopback proxy (`claude-code gateway proxy`).
6. Runs `claude-code doctor` and `claude-code configure models --check` to report overall health and routing readiness.

For day-to-day rebuilds after pulling or editing Go code, run `make install` instead of a full bootstrap. Preview what
install will touch with `claude-code install --dry-run`.

### Credentials and personal settings

- **Guided configuration**: run `claude-code configure` on a terminal to inspect or edit providers, Databricks
  profiles, agent routing, model pins, themes, and editor links.
- **Encrypted vault**: store API keys and environment overrides with `claude-code vault set`. Secrets live only in
  `state/vault-v1.db` or a provider's `auth.command`, never in `settings.json`, plain files, commits, or logs.
- **Machine-local `settings.json`**: `settings.json` is gitignored and owned by each machine. `make install` never
  overwrites an existing one; use `claude-code configure history --snapshot` or `claude-code configure restore` to
  snapshot or roll back changes (`FORCE=1 make install` resets everything after writing a backup).

For every agent's config paths, Databricks workspace setup, VS Code skill deduplication, and troubleshooting commands,
see [docs/reference/setup.md](docs/reference/setup.md) and [rules/settings-management.md](rules/settings-management.md).

### Quick tour

```bash
claude-code --menu                                      # interactive command picker
claude-code doctor                                      # verify paths, vault, credentials, proxy, prompts, remotes
claude-code configure models --check                    # verify provider logins and discovered models
claude-code claude                                      # launch Claude Code (also: codex, gemini, copilot, opencode)
claude-code databricks                                  # launch Claude Code on a Databricks workspace profile
claude-code gateway resolve opencode --pool databricks  # inspect the resolved route without launching
claude-code agents dispatch -- "Review this branch."    # dispatch a task across ready tier slots
claude-code agents dashboard                            # live view of dispatches, lanes, proxy, vault, usage
claude-code workflow run evaluate-code --format tree    # run a declarative SKILL.md workflow
claude-code memory search <terms>                       # search the shared memory bank
claude-code graph stats                                 # inspect the repository codegraph
```

Every verb supports `-h`, and `claude-code -h` prints the grouped command list.

## Repository Overview

This repository **is** `~/.claude` (or can be developed in a separate checkout before installing). It combines the Go
harness, prompt assets, editor extensions, themes, and container tooling alongside untracked local state.

### Directory map

| Path | Tracked | Holds |
| --- | --- | --- |
| `cmd/` | Yes | Entry points for the 3 binaries: `claude-code`, `harness-hook` (`.hookd`), and `rtkwrap` (`.rtkwrap`) |
| `internal/` | Yes | All Go packages across 14 strict downward layers (`platform` at rank 0 through `cli` at rank 12) |
| `agents/` | Yes | Thin cross-agent subagent wrappers (`claude`, `codex`, `copilot`, `gemini`, `opencode`) |
| `commands/` | Yes | Slash-command definitions (`/graph`, `/memory`, `/plan`, `/review`) |
| `rules/` | Yes | Harness standards and guidance indexed by [rules/manifest.json](rules/manifest.json) |
| `skills/` | Yes | Reusable on-demand skills and declarative workflow specs (`SKILL.md`), synced to `~/.agents/skills/` |
| `mods/` | Yes | TypeScript extensions (`agents-chat`, `codemode`, `dispatch-spawn`, `slash-usage`) |
| `vscode/` | Yes | VS Code extensions: [databricks-models](vscode/databricks-models/README.md) and [agents-view](vscode/agents-view/README.md) |
| `theme/` | Yes | Shared color palette and themes for OpenCode, Copilot, Gemini, Ghostty, and statusline ([theme/README.md](theme/README.md)) |
| `container/` | Yes | Ubuntu and nested-Podman container image scripts (`make image`, `make image-audit`) |
| `docs/` | Yes | Reference documentation ([docs/README.md](docs/README.md)) and plan template |
| `memory/` | Local repo | Shared Markdown + SQLite memory bank across workspaces (never pushed with project repos) |
| `plans/` | Local | Dated design plans (`YYYY-MM-DD-<slug>.md`), filed per repo name (`claude-code paths plans`) |
| `state/`, `settings.json` | Untracked | Encrypted vault (`state/vault-v1.db`), runtime sockets/logs, and machine-local Claude settings |

### How the pieces fit

- **Three Go binaries**:
  - `bin/claude-code` — the full CLI, loopback proxy daemon, codegraph, workflow engine, and setup tooling.
  - `bin/.hookd` — slim standalone hook binary (`<= 27 MiB`), built without `internal/cli` or vendor SDKs so hook
    invocations stay fast and lightweight.
  - `bin/.rtkwrap` — minimal shell-rewriting shim (`< 5 ms`) that routes read-heavy CLI commands through `rtk`.
- **Providers, routing, and proxy**: a *provider* is an endpoint platform, a *profile* is an account on it, and a
  *model* is a plain ID or alias with no route prefix. Group 1 CLIs (`claude`, `codex`, `gemini`) stay family-locked on
  Databricks and widen unserved models back to their native provider; Group 2 surfaces (`opencode`, `copilot`, and the
  `pi` runner) discover all `READY` chat endpoints across workspaces. See
  [docs/reference/core-concepts.md](docs/reference/core-concepts.md) and [rules/providers.md](rules/providers.md).
- **Hooks without a blocking safety gate**: hook modules (`rewrite`, `guide`, `remember`, `spawn`, `filing`, `claims`,
  `mask`) report findings, inject memory and guidance, track advisory file claims, and mask secrets in output without
  blocking, denying, or stalling sessions. See [rules/hooks.md](rules/hooks.md).
- **14-layer downward architecture**: Go packages live under `internal/` and `cmd/` according to machine-readable rules
  in [internal/assets/layers.toml](internal/assets/layers.toml):
  - Imports flow strictly downward (`higher rank -> lower rank`); same-rank units are isolated except `core` (rank 1).
  - `platform` (rank 0) and `core` (rank 1) use the Go standard library only; `core` holds pure types and interfaces.
  - Third-party modules are allowed from `store` (rank 2) upward, with explicit constructor wiring (no blank imports).
  - `claude-code graph check` reports layer, complexity, and comment findings without blocking builds. See
    [docs/reference/layers.md](docs/reference/layers.md).

### Package and layer map

The Go package tree and layer dependency graph below are generated from
[internal/assets/layers.toml](internal/assets/layers.toml) and the working tree (`make docs WHAT=structure FIX=1`).

<details>
<summary>Expand full 14-layer package tree and Mermaid dependency graph</summary>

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

</details>

## Development

```bash
make compile                        # build the three binaries under bin/ (no install)
make install                        # compile, install into INSTALL_DIR, seed settings.json if absent
make test                           # go test -race -count=1 ./... (PKGS=... TEST_FLAGS=...)
make bench                          # go test -bench=. -benchmem on workflow, toolset, and bank
make lint                           # read-only checks: gofmt, vet, graph check, shell, help width, plans
make audit                          # full pre-push gate: lint, vulnerability check, prompt and plan checks
make format                         # refresh gofmt, settings, memory index, README structure, graph, skills
make docs                           # check README structure, plan index, and graph findings (WHAT=... FIX=1)
make image-audit                    # run make audit inside a fresh Ubuntu container
make help                           # list all Makefile targets
```

Standard verification order for changes: `go build ./...`, `go vet ./...`, `claude-code graph check`, live verification
on real input, and `make test`.

## Further reading

- [docs/README.md](docs/README.md) — index of reference docs (`setup.md`, `core-concepts.md`, `layers.md`) and templates
- [CLAUDE.md](CLAUDE.md) — concise contributor index, vocabulary, and hard rules
- [AGENTS.md](AGENTS.md) — entry point for non-Claude agents working in this repo
