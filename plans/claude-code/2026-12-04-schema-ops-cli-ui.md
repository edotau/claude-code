# Plan: Operations, CLI surface, UI, statusline, editor sync and environment tools

Suggested slug: schema-ops-cli-ui

Date: 2026-12-04. Snapshot: `/Users/edotau/.claude` codegraph audit.

Status: draft (note: [2026-12-04-rulings.md](2026-12-04-rulings.md) initially left the CLI verb table, setup and
doctor uncatalogued by choice; this draft maps the ~51,000 non-test Go LOC uncovered by the codegraph so `ops/` and
`cli/` stay cleanly separated when built).

## Context

**Codegraph evidence.** In the old repo, `internal/cli` has **84 internal imports** (the highest fan-out in the
entire codebase) and `internal/dev/doctor` has **53 internal imports**, while `internal/cli/ui/helptext` (116
callers) and `internal/cli/ui/ansi` (30 callers) caused 47 upward imports from lower layers:

| Old package cluster | Files | Non-test LOC | Fan-out | Role |
| --- | --- | --- | --- | --- |
| `internal/cli` + `cli/gatewayresolve` | 44 | 14,066 | 84 | verb routing, flag parsing AND business logic mixed together |
| `internal/cli/menu` + `cli/ui/{tui,statusline,table,theme,ansi,helptext}` | 43 | 12,802 | 28 | interactive menu, TUI widgets, Claude Code statusline, terminal formatting |
| `internal/cli/vscode` + `internal/dev/desktop` | 13 | 3,386 | 15 | VS Code extension/keybinding/model sync, Claude Desktop config sync |
| `internal/dev/doctor` + `internal/dev/preflight` | 23 | 6,910 | 53 | read-only health checks, credential/MCP/tool/hook/prompt/proxy diagnostics |
| `internal/dev/setup` + `internal/dev/configure` + `internal/dev/vaultdoc` | 24 | 6,082 | 23 | install binaries/links/tools, guided config, `settings.json` restore, vault docs |
| `internal/dev/databricks` + `internal/dev/{scm,github}` | 16 | 6,082 | 21 | Databricks CLI/OAuth/INI import-export/budget API, git/gh helpers |
| `internal/remote/network/{browser,pki,remote}` + `remote/websearch` | 19 | 4,329 | 12 | browser setup/WSL bridge, corporate CA/PKI bundle, SSH+tmux remote attach, Tavily web search |
| `container/` | 3 | shell/Docker | — | `Dockerfile`, `image.sh`, `nested-podman-entrypoint.sh` |

## 1. The strict `ops/` vs `cli/` vs `platform/ansi` split

| Layer (rank) | Package | Responsibility | Rule |
| --- | --- | --- | --- |
| `platform` (0) | `platform/ansi`, `platform/textx` | ANSI styles, tables, wrapping, `PrintSecrets` (R14) | stdlib only; no upward imports into `cli` ever again |
| `tool` (6) | `tool/web`, `tool/browser`, `tool/pki` | Tavily web search (+ MCP server), browser detection/WSL open, corporate CA bundle/PKI | reusable by drivers, proxy, and ops |
| `ops` (11) | `ops/{install,configure,doctor,statusline,usage,databricks,vscode,desktop,remote}` | all operational workflows returning typed structs (no `flag.FlagSet`, no `os.Exit`, no `fmt.Println` business logic) | testable and callable from both CLI and future RPC |
| `cli` (12) | `cli` + `cli/menu` + `cli/tui` | verb table, flag parsing, calling one `ops`/`flow`/`tool` method, rendering text/JSON (`--format text\|json`) | thin shell; zero persistence or business logic |

## 2. CLI verb table (`internal/cli`)

Every verb accepts `--format text|json`, exits `0` (ok), `1` (runtime error), `2` (usage error), and maps to one
owning package:

| Group | Top-level verb | Owning layer | Subcommands / scope |
| --- | --- | --- | --- |
| Codegraph (Feature 1) | `graph` | `tool/codegraph` | `sync`, `stats`, `symbol`, `callers`, `callees`, `implementers`, `dependents`, `dependencies`, `impact`, `cycles`, `check`, `pkgs`, `view`, `split`, `overlaps`, `chunks`, `readme`, `query`, `serve` |
| Providers & Auth | `anthropic`, `databricks`, `vault` | `provider`, `ops/databricks`, `store/vault` | interactive launch, Databricks `login\|import\|export\|check`, vault `init\|set\|get\|ls\|rm\|rotate-key\|import` |
| Agents & Routing | `claude`, `codex`, `copilot`, `gemini`, `opencode`, `gateway`, `agents` | `driver`, `proxy`, `run`, `flow` | interactive CLI launches; `gateway resolve\|proxy`; `agents dispatch\|wait\|status\|result\|cancel\|tree\|msg\|sync\|codemode\|mcp` |
| Plans, Workflows & Lanes | `plan`, `worktree`, `review` | `flow/{order,plan,lane,review}` | `plan ready\|task\|lint\|paths`; `worktree create\|commit\|land\|clean\|list\|sweep`; `review loop\|simplify` |
| Memory & Index | `memory`, `index` | `memory`, `tool/instruction` | `memory search\|recall\|remember\|update\|dream\|meditate\|reindex\|stale\|import`; `index --write\|search` |
| Diagnostics & Usage | `doctor`, `usage`, `failures`, `clean` | `ops/{doctor,usage,install}`, `flow/coord` | read-only checks, token/cost/quota reports + `usage sync`, failure board, state cleanup (`--dry-run`) |
| Setup & Environment | `install`, `configure`, `network`, `tailscale`, `vscode`, `desktop` | `ops/*`, `tool/{browser,pki,web}`, `net` | binary/link/tool install, guided setup + `settings.json` restore, websearch/browser/remote/pair, editor config sync |

`agents ask` and `coworker` are permanently removed (`2026-12-04-rulings.md`).

## 3. Operational subsystems (`internal/ops/`)

### 3.1 `ops/install` — Build, install, links and LaunchAgents

- Builds/installs the 3 binaries (`claude-code`, `.hookd`, `.rtkwrap`), applies optional macOS codesigning (`CODESIGN_ID`) so macOS Background Items stops re-notifying on rebuilds.
- Installs/verifies pinned external tools (`mdsmith`, `rtk`, `typos`, Go dev tools) when `--tools` is given.
- Creates symlinks/projections for agent configs, `skills/`, `agents/`, and `memory/` (pointing Claude Code's native
  per-project memory directory at `memory/`).
- **Hard rule 1:** never overwrites an existing `~/.claude/settings.json`; seeds only if absent, formats only via
  `configure fmt`, resets only on explicit `configure restore` from `vault` `settings_backups`.
- Manages macOS LaunchAgents (`com.edotau.claude-code.clip`, optional scheduled `memory meditate` / `dream` jobs)
  via `platform/os`.

### 3.2 `ops/configure` and `ops/databricks`

- Guided interactive setup and non-interactive verbs for vault overlays (`providers`, `capabilities`, `routing`,
  `models`, `proxy-teams`, `prices`) using the YAML-edit → strict-decode → JSON-store flow.
- `ops/databricks`: reads/writes `~/.databrickscfg` INI profiles, runs PKCE OAuth browser login + M2M service
  principal pairing, queries Databricks serving endpoints (`LiveModels`) and workspace spend budgets (read-only
  `Action: report`), runs `databricks check --all`.

### 3.3 `ops/doctor` — Composable read-only checks

Replaces the 19-file, 53-import monolith with one typed check interface:

```go
type Check interface {
    Name() string          // e.g. "paths", "vault", "proxy", "credentials", "hooks", "prompts", "mcp", "codegraph"
    Group() string
    Run(ctx context.Context) []Finding
}
// Finding{Check, Severity, Status (ok|warn|fail|skip), Summary, Detail, FixCommand}
```

- Runs checks in parallel via `platform/parallel` with per-check timeouts.
- Includes `doctor paths` (prints `PLANS_DIR`, `PLAN_DRAFTS_DIR` and their `PathSource` per `rulings.md`),
  `doctor prompts` (`skilldoc/shape` + broken links), `doctor hooks` (p95 latency + `.hookd` binary size),
  `doctor credentials` (`Inventory` + `Reach`), `doctor proxy` (daemon health, spend cap, `mask.sock`), and
  `doctor memory` (stale code citations from the unified graph).
- Strictly read-only (no side effects, no gates).

### 3.4 `ops/statusline` — 50 ms budget

- Reads Claude Code's stdin status JSON + `sessions/<sid>/context.json` + read-only `ledger.db` (`?mode=ro`, 50 ms
  budget) + `quota.json` + live `agents tree` count.
- Never triggers network calls, never opens SQLite read-write, never runs `graph sync`.
- Renders one compact line via `platform/ansi`: model/route, context bar %, session tokens (`+` if dispatch running),
  7-day quota %, active dispatches, open failures.

### 3.5 Editor, remote and container glue (`ops/{vscode,desktop,remote}`, `tool/{browser,pki}`, `container/`)

- `ops/vscode`: syncs VS Code settings, keybindings, extension state and model picker entries (reads `Inventory` and
  `vendorcfg`, avoiding direct driver imports — closing the `cli/vscode <-> driver/gemini` co-change coupling!).
- `ops/desktop`: manages Claude Desktop MCP/model configuration transactionally with backup/revert.
- `ops/remote`: SSH + tmux pane management (`network remote`), port forwarding, clipboard bridge (`clip.sock`).
- `tool/browser` & `tool/pki`: macOS/Linux/WSL browser detection and URL opening; corporate CA root/issuing cert
  fetching (`PKI_*`, `CORP_SITES`) into a typed config instead of raw env parsing.
- `container/`: keeps `Dockerfile`, `image.sh`, and `nested-podman-entrypoint.sh` outside Go layers, updated only
  when container runs are exercised.

## 4. Open decisions

- [ ] **D1 — Interactive TUI library for `cli/menu` and `cli/tui`.**
  (a) Keep standard-library ANSI/raw-terminal TUI (zero extra dependency tree, matches today's `cli/ui/tui`).
  (b) Adopt Bubble Tea (`charmbracelet/bubbletea`). Recommended: (a) — `cli/menu` is a small selector/dashboard;
  stdlib keeps binary size down and has no transitive churn. Answer: —
- [ ] **D2 — When `ops/vscode`, `ops/desktop` and `tool/pki` are built.**
  Treat them as post-core operational modules (built after `flow`, `hooks`, `doctor` and `statusline` are live),
  keeping the core build order lean. Recommended: yes. Answer: —
