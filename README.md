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
3. Builds committed `HEAD` and installs `bin/claude-code`, `bin/.hookd`, `bin/.rtkwrap`, and `bin/rtk`, seeds
   `settings.json` only if absent, syncs Gemini hooks, rebuilds the instruction index, and restarts the proxy if the
   binary changed (`make install`).
4. Links skills into `~/.agents/skills/`, generates `~/.gemini/config/GEMINI.md` and syncs the codex, copilot, gemini and
   opencode hook files (`claude-code agents sync --replace`).
5. Applies themes across OpenCode, Copilot, Gemini, and Ghostty (`claude-code configure theme --apply`), links the VS
   Code extensions (`make setup-vscode`), ensures the Codex app-server daemon is running (`make setup-codex`), and
   starts the loopback proxy (`claude-code gateway proxy --start`).
6. Runs `claude-code doctor` and `claude-code configure models --check` to report overall health and routing readiness.

For day-to-day rebuilds after pulling or committing Go code, run `make install` instead of a full bootstrap. Install
builds committed `HEAD` from a private clone, so uncommitted edits are left out and the version carries no `-dirty`;
`make compile` builds the working tree into `bin/`. Preview what install will touch with
`claude-code install --dry-run`.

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
| `cmd/` | Yes | Entry points for the 3 binaries: `claude-code`, `hookd` (`.hookd`), and `rtkwrap` (`.rtkwrap`) |
| `internal/` | Yes | All Go packages across 14 strict downward layers (`platform` at rank 0 through `cli` at rank 12) |
| `agents/` | Yes | Thin cross-agent subagent wrappers (`claude`, `codex`, `copilot`, `gemini`, `opencode`) |
| `rules/` | Yes | Harness standards and guidance indexed by [rules/manifest.json](rules/manifest.json) |
| `skills/` | Yes | Reusable on-demand skills and declarative workflow specs (`SKILL.md`), synced to `~/.agents/skills/` |
| `mods/` | Yes | TypeScript extensions (`agents-chat`, `codemode`, `dag-flow`, `dispatch-spawn`, `image-peek`, `slash-usage`, `statusline`) |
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
  [docs/reference/core-concepts.md](docs/reference/core-concepts.md) and [rules/agents-providers.md](rules/agents-providers.md).
- **Hooks without a blocking safety gate**: hook modules (`rewrite`, `guide`, `remember`, `spawn`, `quality`, `claims`,
  `mask`) report findings, inject memory and guidance, track advisory file claims, and mask secrets in output without
  blocking, denying, or stalling sessions. See [rules/tools.md → Hooks](rules/tools.md#hooks-hookd).
- **14-layer downward architecture**: Go packages live under `internal/` and `cmd/` according to machine-readable rules
  in [internal/assets/layers.toml](internal/assets/layers.toml):
  - Imports flow strictly downward (`higher rank -> lower rank`); same-rank units are isolated except `core` (rank 1).
  - `platform` (rank 0) and `core` (rank 1) use the Go standard library only; `core` holds pure types and interfaces.
  - Third-party modules are allowed from `store` (rank 2) upward, with explicit constructor wiring (no blank imports).
  - `claude-code graph check` reports layer, complexity, and comment findings without blocking builds. See
    [docs/reference/layers.md](docs/reference/layers.md).

### Package and layer map

The full 14-layer package tree and the layer dependency graph are generated into
[docs/reference/layers.md](docs/reference/layers.md#5-package-and-layer-map-generated) (`make docs WHAT=structure FIX=1`).

## Development

```bash
make compile                        # build the working tree's three binaries under bin/ (no install)
make install                        # build committed HEAD, install into INSTALL_DIR, seed settings.json if absent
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
