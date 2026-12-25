# CLAUDE.md

Short index of the `claude-code` harness (`github.com/edotau/claude-code`). Architecture and the approved 14-layer
layout live in [docs/reference/layers.md](docs/reference/layers.md) and
[internal/assets/layers.toml](internal/assets/layers.toml); design records live in
[plans/claude-code/README.md](plans/claude-code/README.md).

## What this repo is

Ground-up rebuild of `claude-code`: three Go binaries (`cmd/claude-code`, `cmd/hookd` <= 27 MiB, `cmd/rtkwrap`
< 5 ms) across 14 strict downward layers (`0 platform` .. `13 cmd`), plus the prompts (`agents/`, `rules/`, `skills/`),
TypeScript extensions (`mods/`), container assets (`container/`), and shared `memory/` bank.

## Vocabulary

- `agent` = vendor CLI (`claude`, `codex`, `copilot`, `gemini`, `opencode`, and `qwen` for launches on `magnitude`
  only); `pi` is a runner, never an agent.
- `provider` = endpoint platform (`anthropic`, `openai`, `google`, `github`, `databricks`); `profile` = account under a
  provider; `model` = plain id with no route prefix.
- `abilities` = typed capabilities (`cli:`, `mcp:`, `builtin:`, `extension:`, `skill:`) declared in
  `internal/core/capability` and resolved through `internal/tools/toolset`.
- `vault` = the single name for credential, env, and overlay storage (`store/vault`, `claude-code vault`); output
  masking is `hooks/mask` on `platform/redact` and `doctor mask`.
- `jev` = local Open-Jev System One decision primitive (`127.0.0.1:11401`, `/v1/systemone`: `choice`, `score`, `noul`);
  advisory/routing only and fail-open per R40 ([docs/reference/system-one.md](docs/reference/system-one.md)).
- `PLANS_DIR` / `PLAN_DRAFTS_DIR` = resolved in one place (`internal/platform/paths.ResolvePlans`); defaults
  `<config dir>/plans/<repo name>/` with its `drafts/` and `handoffs/` folders (origin's repository name, else the
  checkout folder's name; `claude-code paths plans` prints them).

## Agent Roster (`agents/`)

Dispatch with the roster types in `agents/` rather than generic built-ins (`rules/agents-providers.md`):

- `claude` — general worker (use `subagent_type: "claude"`, never `general-purpose`); `Explore` — fast read-only scout;
  `Plan` — dated plan architect.
- `codex` — cross-family review and second-pass debug; `copilot` — mechanical edits and repairs; `gemini` — deep/web
  research; `opencode` — coding and docs (warm `serve` or `--runner pi`).
- Fan-out leaves and Databricks dispatches pass `--pool databricks` (`--agent auto` uses beta Jev `agent_select`).
- A single task with no route flags runs through the opencode middle to a pi worker; with no usable middle it falls
  back to pi directly (`agents dispatch` and `plan run` orders alike).

## Hard rules

1. **Greenfield code only:** never copy or port Go code from the harness this one replaced; treat it as reference only.
2. **Strict downward layers:** follow [internal/assets/layers.toml](internal/assets/layers.toml) (`0 platform` ..
   `13 cmd`), no duplicate directory or file names, no stdlib-colliding package names, clean one-word file names (or
   `a_b.go` only when needed — never redundant package prefixes like `hooks/hooks_setup.go`), explicit constructor
   wiring only (no blank-import registration).
3. **No new restriction hooks (R40):** the `scan` gate ([docs/reference/scan.md](docs/reference/scan.md)) is the one
   hook that denies or asks, and an entry joins it only when the owner asks; every other check reports and does not
   block, deny, ask, or wait.
4. **Secrets live only in `state/vault-v1.db` or a provider's `auth.command`:** never in plain files, `settings.json`,
   commits, or logs.
5. **No AI attribution anywhere:** commits, pull requests, code comments and the files the harness generates carry no
   co-author trailer or "written/generated/created by" statement naming the harness or any provider or agent
   (Claude, Anthropic, Codex, OpenAI, Copilot, Gemini, Antigravity, OpenCode), whether this session or an external
   agent writes them; scan `ai-attribution` and `ai-attribution-comment` deny them.
6. **Reviewers edit:** a review is a full workflow that fixes what it finds, on any runner. `--read-only` is a caller's
   choice for one task, never forced by a role; handle a risk in code instead of taking an ability away
   (`rules/standing-requirements.md` 29, 30).
7. **Build verification:** while building a feature, verify with `go build ./...`, `go vet ./...`,
   `claude-code graph check` (report-only), and live checks on real input.

## Go does it: call the tool

These run the same Go code in every agent CLI. Use one instead of composing the steps by hand, and act on what it
returns. The first name is a tool on the `harness` MCP server; the command is the same thing from a shell.

| Need | Call |
| --- | --- |
| 2+ independent reads, searches, checks or disjoint-file steps | `run_goroutines` (`ctx_batch` for shell commands) |
| Search code, docs, GitHub or the web | the `Explore` agent (`explore` in other CLIs); where no subagent can start, `graph_slice`, `web_search` and `web_fetch` |
| A function with its callers | `graph_slice` · `claude-code graph slice` |
| Prove a change is ready | `verify_changes` · `claude-code review verify` |
| Worktree lane: create, gate, land, sweep | `worktree_lane` · `claude-code worktree` |
| Multi-step work with typed stages | `claude-code workflow inspect <name>`, then `workflow run <name>`: `problem-solving`, `benchmark`, `codegraph`, `doc-sweep`, `validate` |
| Disjoint parts for a multi-package edit | `claude-code graph split`, then one lane or `agents dispatch` per part |
| Write, check and tick a plan | `claude-code plan new`, `plan check`, `plan tick` |
| Review and fix a diff | `claude-code review run` |

## Working guidelines

- Lead with the result; no filler, praise, or hyperbole. State exact file paths, commands, and observations.
- **A real branch before any worktree:** ask the user whether new work starts fresh from main or from the head of the
  current branch, then `claude-code worktree create <name> --from main|current`; never choose for them, and never use
  `git worktree add -b` or `EnterWorktree` by name (scan `git-branch`). Finish with `worktree land <name>`, so the real
  branch is in the main folder to review and ship, or report the switch command it prints.
- Edit in disjoint worktrees when running parallel lanes; root-shared files (`go.mod`, `go.sum`, `internal/assets/layers.toml`,
  `README.md`, `Makefile`, `CLAUDE.md`, `internal/cli/root.go`) are owned by the root coordinator.
- **Commits follow the project:** in the `claude-code` harness repository, commit a verified change (or land the lane)
  without asking, then run `make install` when nothing is in flight (`claude-code gateway proxy --status` shows
  `inflight=0 leases=0` and `claude-code agents dashboard --tree --status running` reports no running dispatches; if
  busy, commit first and hold the install). In any other repository, check its own instructions first (`CLAUDE.md`,
  `AGENTS.md`, `CONTRIBUTING.md`); when they do not say, ask before committing. Do not push unless asked.
- Every plan file in `plans/<repo name>/` uses `YYYY-MM-DD-<slug>.md` (drafts go under `plans/<repo name>/drafts/`).
- For Jev / System One integrations, keep control flow and deterministic checks in Go, send lean structured JSON
  (`what`/`not_for`/`examples` criteria) in one prefix-cached batch, and threshold calibrated probabilities rather than
  training single-head LoRAs upfront ([docs/reference/system-one.md](docs/reference/system-one.md)).

## Commands

| Task | Command |
| --- | --- |
| Build the working tree's binaries (no install) | `make compile` |
| Install committed `HEAD` into the checkout, seed settings | `make install` |
| Check before a push | `make lint` · `make audit` |
| Vet packages | `make vet` |
| Run Go tests (`-race`), then `mods/` tests | `make test` (`PKGS=... TEST_FLAGS=... FILES=...`) |
| Prove the dispatch paths on real models | `make smoke` |
| Run Go benchmarks (`-benchmem`) | `make bench` (`BENCH_PKGS=... BENCH_FLAGS=...`) |
| Report structure-map drift, plan index and layer findings | `make docs` (`WHAT=plan,graph` picks) |
| Regenerate the package and layer map (`docs/reference/layers.md`) | `make docs WHAT=structure FIX=1` |
| Query codegraph (see `rules/memory-graph.md`) | `claude-code graph slice\|stats\|callers\|impact\|split\|serve` |
| Resolve plans/drafts dirs | `claude-code paths plans` |
