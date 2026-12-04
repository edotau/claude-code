# Handoff: Parallel Rebuild Orchestration Plan (Empty Directory → Full Harness)

Suggested slug: rebuild-orchestration-handoff

Date: 2026-12-04. Status: approved-ready handoff for a fresh Gemini orchestrator session.

Target repository: `/Users/edotau/claude-code` (currently holds `plans/` only; no `.git`, no `.go` files).
Reference repository (read-only; NEVER port Go code): `/Users/edotau/.claude`.

## Standing Rulings (Non-Negotiable)

All rules from [2026-12-04-rulings.md](2026-12-04-rulings.md) and [2026-12-04-decisions.md](2026-12-04-decisions.md):

1. **Greenfield from empty directory:** write every `.go` file from scratch against the approved schemas. Never copy
   Go code from `/Users/edotau/.claude`. Prompts (`AGENTS.md`, `CLAUDE.md`, `Makefile`, `rules/`, `skills/`,
   `agents/`) come over incrementally per feature through an edit pass (no test rules, no safety-gate text, no
   `coworker` or `agents ask`, no old `internal/` paths).
2. **NO TESTS until a whole feature is finished:** zero `*_test.go`, `Test*`, `Benchmark*`, `Fuzz*`, `Example*`, or
   test fixtures while building a feature. Verify every wave with `go build ./...`, `go vet ./...`,
   `claude-code graph check` (once F1 lands), and real live checks. Ask the owner after a whole feature finishes.
3. **Approved 14-layer structure (M1 approved):** [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md)
   — strict downward imports (`0 platform` → `13 cmd`), no duplicate directory names, no stdlib-colliding package
   names, no file named after its directory or a sibling package.
4. **3 binaries only (M2 approved):** `cmd/claude-code`, `cmd/harness-hook` (`.hookd` ≤ 27 MiB), `cmd/rtkwrap`
   (`.rtkwrap` < 5 ms). `cmd/goanalyze` is dropped; Go complexity/comment checks fold into `claude-code graph check`.
5. **No safety gate & no R40 gates (M3/M4/M5 approved):** zero `safety` hook module; `graph check` is report-only;
   no vault scope refusal; no spend-cap holds gating; no `> 15 dirs` approval gate.
6. **One name `vault`:** `store/vault`, `hooks/mask`, `doctor mask` (never `secrets`).
7. **Memory & worktree receipts (M7 approved):** single shared `memory/` bank on disk with native Claude Code layout
   + `[[wikilinks]]` + NO splitting by length + hook-automated upkeep; `state/memory/memory.db` is co-primary and owns
   `doc_scopes` (`repo`, `project`, `keyword`) + repo-sectioned `MEMORY.md` projection. Worktree receipts live in git
   refs (`refs/lanes/<lane>/{landed,ejected}`) + `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`, never `memory/worktrees/`.
8. **Single `PLANS_DIR` / `PLAN_DRAFTS_DIR` resolver:** `platform/paths.ResolvePlans` (defaults `<repo>/plans` and
   `<state>/drafts`).
9. **Explicit constructors only:** no blank-import (`_ "..."`) registration.

---

## Step 1: Preflight Check Results (Live Verified 2026-12-04)

Verified live against `/Users/edotau/.claude` before handoff:

| Check | Live Status | Notes / Action Needed |
| --- | --- | --- |
| Databricks `dev`, `qa`, `prod` | **PASS (`ok` × 3)** | `claude-code databricks check --all` → all 3 `ok`; **56/56 models `READY`** on every profile (`dev`, `qa`, `prod`). Service principals (SP) verified on all 3 — headless dispatches work immediately. |
| Databricks `--user` OAuth on `qa` & `prod` | **WARN (optional)** | `dev` user OAuth is signed in; `qa` and `prod` are `needs_login` for `--user` only (SP works). Only needed if you ever pass `--user`: run `claude-code databricks login --user --profile qa` and `--profile prod`. |
| First-party Anthropic Fable (`claude-fable-5-2`) | **PASS** | `claude-code agents dispatch --dry-run --agent claude --provider anthropic --profile ultra --model fable` → **PASS** (`claude · anthropic·ultra · claude-fable-5-2`). Headless token set. |
| Databricks Astra (`databricks-gpt-6-astra`) | **PASS** | Verified `--dry-run` via `--agent codex --provider databricks --profile <dev\|qa\|prod> --model databricks-gpt-6-astra`. |
| Databricks Argon (`databricks-gemini-4-argon`) | **PASS** | Verified `--dry-run` via `--agent claude --provider databricks --profile <dev\|qa\|prod> --model databricks-gemini-4-argon --runner pi` (recommended: Pi runner is 110/110 vs raw `gemini` 20%) and `--agent gemini --provider databricks --profile <dev\|qa\|prod>`. |
| Databricks Sonnet (`databricks-claude-sonnet-5-5`) | **PASS** | Verified `--dry-run` via `--agent claude --provider databricks --profile <dev\|qa\|prod> --model databricks-claude-sonnet-5-5 --runner pi`. |
| Databricks pool models (`READY` on all 3 profiles) | **PASS** | `databricks-claude-opus-5-5`, `databricks-claude-sonnet-5-5`, `databricks-claude-haiku-5-5`, `databricks-gpt-6-astra`, `databricks-gpt-6-1-sol`, `databricks-gemini-4-argon`, `databricks-gemini-3-8-flash`, `databricks-kimi-k3`, `databricks-glm-5-3`, `databricks-qwen35-122b-a10b`. |
| Proxy daemon (`127.0.0.1:18765`) | **NEEDS RESTART** | Running PID 23888 on older build `c2aa1402759c`. Run `claude-code gateway proxy --restart --if-changed` first. |
| CLI binaries & toolchain | **PASS** | `claude` 2.1.328, `codex` 0.171.0, `copilot` 1.0.119, `gemini` 1.5.24, `opencode` 2.4.4, `pi` 1.6.0, `go` 1.27.4, `git` 2.56.0, `rtk` 1.1.0, `make`, `gh`, `tmux`, `golangci-lint`, `yamlfmt`. |
| In-flight concurrency slots | **0 / 72 free** | 24 per Databricks profile × 3 profiles; plenty of headroom for 100% parallel waves. |
| `/Users/edotau/claude-code` git repo | **NOT INITIALIZED** | Directory has `plans/` only and no `.git` yet. **Step 1 must run `git init -b main` and commit Feature 0 before creating any linked worktree.** |
| Served model cache freshness | **15 h old** | Fetched `2026-12-03T13:55Z` (24 h TTL). Run `claude-code doctor --refresh` once > 24 h. |

### Exact Step 1 Commands (Run First in the New Session)

```bash
# 1. Refresh proxy to current build and refresh served-model cache
claude-code gateway proxy --restart --if-changed
claude-code doctor --refresh

# 2. Initialize /Users/edotau/claude-code as a git repo (required before worktrees)
cd /Users/edotau/claude-code
git init -b main

# 3. Verify all 3 Databricks profiles + Fable resolve cleanly
claude-code databricks check --all
claude-code gateway resolve claude --provider anthropic --profile ultra --model fable
```

*(Owner setup needed right now: **none** for SP-backed Databricks + Anthropic `ultra` Fable. Optionally run `claude-code databricks login --user --profile qa` and `--profile prod` only if interactive `--user` Databricks logins are wanted.)*

---

## Step 2: Model Routing, Rotation & Two-Tier Delegation Architecture

### 2.1 Model Tiers & Profile Rotation

**Mandatory flag rule (verified live):** `--profile` ALWAYS requires `--provider` (`--provider databricks --profile <dev|qa|prod>` or `--provider anthropic --profile ultra`). Rotate parallel dispatches round-robin across `dev`, `qa`, `prod` so no single workspace hits TPM limits (max 24 slots/profile, 72 total).

| Tier | Models & Verified Dispatch Invocation | When Used |
| --- | --- | --- |
| **L0 — Root Coordinator** | Fresh Gemini session (you) on `/Users/edotau/claude-code` `main` | Wave sequencing, creating/landing worktrees, owning root shared files (`go.mod`, `layers.toml`, `README.md`, `Makefile`, `CLAUDE.md`), running live checks & `graph check`. Writes no bulk package code. |
| **L1 — High-Level Sub-Orchestrators, Hard Core Algorithms & Cross-Family Reviews** | Rotate 3 frontier models across 3 families:<br/>1. **Databricks Astra:** `--agent codex --provider databricks --profile <dev\|qa\|prod> --model databricks-gpt-6-astra --effort high`<br/>2. **Databricks Argon:** `--agent claude --provider databricks --profile <dev\|qa\|prod> --model databricks-gemini-4-argon --runner pi`<br/>3. **First-Party Fable:** `--agent claude --provider anthropic --profile ultra --model fable` | **Astra & Argon (Databricks):** own complex multi-package feature sub-worktrees (spawn & collect L2 leaves), author hard algorithms (typed `go/packages` resolver, merge train, proxy codecs, `opencode serve` pool, unified memory graph), and serve as cross-family reviewers.<br/>**Anthropic Fable:** cross-layer interface design sign-off (`core/`), architecture/contract verification, hard tie-breaking, and final-pass deep review on critical waves. |
| **L2 — Bulk Parallel Implementation Leaves (Databricks Pool)** | Rotate evenly across `{dev, qa, prod}`:<br/>• **Primary Go authors (110/110 reliable):** `--agent claude --provider databricks --profile <p> --model databricks-claude-sonnet-5-5 --runner pi`<br/>• **Heavy/complex single packages:** `--agent claude --provider databricks --profile <p> --model databricks-claude-opus-5-5 --runner pi`<br/>• **Other-family parallel diversity (1/3 of 3+ waves, R6):** `--agent codex --provider databricks --profile <p> --model databricks-gpt-6-1-sol`<br/>• **Mechanical / repetitive packages (scanners, normalizers, codecs):** `--agent claude --provider databricks --profile <p> --model databricks-kimi-k3 --runner pi` or `databricks-glm-5-3 --runner pi` | Single-directory, 100% disjoint package implementation inside dedicated linked worktrees. Every leaf runs with `--runner pi` (or `codex`) on Databricks SP — avoiding raw `agy` (20%) and raw standalone `opencode` (25%). |

### 2.2 Zero-Overlap Worktree & Sub-Worktree Protocol (100% Parallel Guarantee)

Why parallel agents normally collide — and the 4 rules that eliminate 100% of merge conflicts:

1. **Strict Directory Ownership (One Package Tree = One Worktree):**
   - Because [2026-12-04-directory-structure.md](file:///Users/edotau/claude-code/plans/2026-12-04-directory-structure.md) enforces `within = "isolated"` at every layer (except `core/`), sibling packages inside a wave NEVER import each other and NEVER touch each other's files.
   - Every parallel lane gets its own linked worktree under `~/worktrees/claude-code/<wave>-<lane>` branched from the wave's immutable `main` base commit.
2. **Root-Owned Shared Files (Never Edited by Parallel Leaves):**
   - Leaves NEVER edit `go.mod`, `go.sum`, `layers.toml`, `README.md`, `Makefile`, `CLAUDE.md`, or `internal/cli/root.go`.
   - **Pre-adding external deps before the wave:** before launching a wave that needs a third-party module (`modernc.org/sqlite`, `BurntSushi/toml`, `x/tools`, `modelcontextprotocol/go-sdk`, `bbolt`, `yaml/v4`, `jsonschema-go`, `copilot-sdk`), Root adds it once on `main` (or runs `go mod tidy` at fan-in), so zero leaves ever conflict on `go.mod`/`go.sum`.
   - **Conflict-free CLI registration:** `internal/cli/root.go` holds a tiny `Register(Verb)` list; each feature wave puts its CLI wiring in its own isolated file `internal/cli/verb_<feature>.go` (`verb_graph.go`, `verb_vault.go`, `verb_gateway.go`, `verb_memory.go`, `verb_agents.go`, `verb_plan.go`, `verb_worktree.go`, `verb_review.go`, `verb_ops.go`), and Root adds the 1-line constructor call at wave fan-in.
   - **Conflict-free `core/` types:** each domain owns its own isolated sub-package (`core/graph`, `core/ids`, `core/status`, `core/route`, `core/meter`, `core/subagents`, `core/reach`, `core/capability`, `core/memo`, `core/event`, `core/servers`, `core/loss`) — 12 disjoint directories built 100% in parallel in Wave 2A!
3. **Two-Level Sub-Worktree Delegation (Sub-Orchestrator → Child Worktrees):**
   - For wide subsystems with 4–10 sibling packages (Drivers, Proxy Dialects, Usage Normalizers, Hook Modules, Ops Modules, Lanes), Root creates ONE parent lane worktree (`~/worktrees/claude-code/w<N>-<subsystem>`) and assigns a **High-Tier Sub-Orchestrator** (`astra`, `argon`, or `fable`):
     1. Sub-Orchestrator first commits the thin shared interface/wiring file inside its parent lane (if not already in `core/`).
     2. Sub-Orchestrator creates N **disjoint child worktrees** branched off its lane tip (`worktree create w<N>-<subsystem>-<pkg>`), each strictly scoped to `owns: internal/<layer>/<subsystem>/<pkg>/`.
     3. Sub-Orchestrator dispatches all N L2 leaves in parallel (`--background`) rotated across `dev`, `qa`, `prod`, waits for all completions, fast-forwards each child branch into its parent lane (guaranteed zero conflicts because directories are disjoint), runs `go build ./... && go vet ./... && claude-code graph check`, and hands back one clean lane branch to Root.
     4. Root runs one cross-family review (`astra` + `argon`, plus `fable` on core/architecture waves), lands the lane onto `main`, runs the wave's live checks, updates `README.md` via `graph readme --write`, and cleans merged worktrees.
4. **Leaf Verification Contract (Every Lane):**
   - Every leaf runs ONLY `go build ./... && go vet ./...` (plus `claude-code graph check` once F1 is live).
   - Every leaf writes **zero tests** and edits **only its `owns:` paths**.
   - Every leaf ends with a structured summary (`changes`, `verify`, `UNFIXED: none`).

---

## Step 3: Complete Start-to-Finish Wave & Worktree Delegation Plan

Every single one of the 14 design plans is mapped below into 11 strictly downward topological waves. Within every
wave, **every lane listed runs 100% in parallel with zero overlapping files**.

### Wave 0 — Layout Record & Repo Bootstrap (Sequential, Root + Fable)
- **Plans:** `rulings`, `directory-structure`, `codegraph` (Phase 0.1)
- **Owner:** Root (`main` on `/Users/edotau/claude-code`) + **Anthropic Fable** audit of initial `layers.toml` & edit-passed root docs
- **Owns:** `README.md`, `layers.toml`, `go.mod`, `AGENTS.md`, `CLAUDE.md`, `Makefile`
- **Live check:** `git status` clean, zero `.go` files, `layers.toml` covers all 14 layers (`0 platform` .. `13 cmd` with `main` + `main-slim` for 3 binaries).

### Wave 1 — Feature 1: Codegraph (The First Feature — Enforces Architecture From Commit 1)
- **Plan:** [2026-12-04-codegraph.md](file:///Users/edotau/claude-code/plans/2026-12-04-codegraph.md)
- **Pre-wave on `main`:** add `modernc.org/sqlite`, `github.com/BurntSushi/toml`, `golang.org/x/tools`, `github.com/modelcontextprotocol/go-sdk` to `go.mod` once (so no parallel leaf touches `go.mod`).
- **Wave 1A (3 parallel lanes — 0 overlap):**
  - `w1a-core-graph` (`owns: internal/core/graph/`) — **Sonnet (`dev`, pi)** — Node, Edge, Tier, Layer, Violation, Split, Chunk, Query, Resolver types
  - `w1a-platform-base` (`owns: internal/platform/{fsx,paths,proc}/`) — **GPT-6.1-Sol (`qa`, codex)** — atomic write, `ResolvePlans` (`PLANS_DIR`/`PLAN_DRAFTS_DIR`), process groups, `GitNUL`
  - `w1a-sqlite` (`owns: internal/store/sqlite/`) — **Sonnet (`prod`, pi)** — WAL/busy_timeout open, `OpenReadOnly`, `Migrate` by `user_version`
- **Wave 1B (3 parallel lanes — 0 overlap, after 1A lands):**
  - `w1b-layers` (`owns: internal/tools/codegraph/layers/`) — **Sonnet (`dev`, pi)** — `layers.toml` decode, `Check` (incl. folded complexity/comment checks & blank-import report), README tree/Mermaid renderer
  - `w1b-extract-go` (`owns: internal/tools/codegraph/extract/`) — **Astra (`qa`, codex)** — import scanner, Go syntax extractor, `go/packages` typed resolver (`exact` calls, `implements`, interface fan-out, `api_hash` dirty narrowing) + parallel sub-leaves for `markdown.go`, `typescript.go`, `python.go` (Kimi/Sonnet on `prod`)
  - `w1b-cli-shell` (`owns: cmd/claude-code/, internal/cli/`) — **Sonnet (`prod`, pi)** — thin `main`, explicit verb registry, `verb_graph.go`
- **Wave 1C (2 parallel lanes — 0 overlap, after 1B lands):**
  - `w1c-index-query` (`owns: internal/tools/codegraph/`) — **Argon (`dev`, pi)** — SQLite schema v1, incremental sync (incl. zero-commit & `git log -M`), callers/callees/impact/cycles/split/overlaps/chunks/side-effects
  - `w1c-mcp` (`owns: internal/tools/codegraph/serve/`) — **Sonnet (`qa`, pi)** — stdio MCP server exposing 11 read-only tools
- **Wave 1 Review & Live Gate:** Fable + Astra review diff; run all Phase 1–9 live checks against `/Users/edotau/.claude` (`graph pkgs` = 1,305 edges, `graph check` = 0 violations, `graph readme --check` exits 0, `graph serve --mcp` lists 11 tools). Edit-pass `rules/codegraph.md`. **Pause to ask owner about F1 tests.**

### Wave 2 — Feature 2: Platform Hubs, Core Types, Store & Observe (Max Parallelism!)
- **Plans:** `schema-platform-foundations`, `schema-usage-budgets`, `schema-orchestration`, `schema-access`, `schema-memory-hooks`, `schema-proxy-router`, `schema-network`, `decisions`
- **Pre-wave on `main`:** add `go.etcd.io/bbolt` and `go.yaml.in/yaml/v4` to `go.mod`.
- **Wave 2A — All remaining Rank-0 `platform` + Rank-1 `core` packages (8 parallel lanes — 0 overlap!):**
  - `w2a-plat-ui` (`owns: internal/platform/{textx,ansi}/`) — **Sonnet (`dev`, pi)** — frontmatter, wrapping, `PrintSecrets`, ANSI/tables/themes
  - `w2a-plat-sys` (`owns: internal/platform/{parallel,httpx,redact,host}/`) — **GPT-6.1-Sol (`qa`, codex)** — bounded worker pool, HTTP clients, secret redactor + `mask.sock` client, clipboard/launchd
  - `w2a-plat-shell` (`owns: internal/platform/shell/`) — **Sonnet (`prod`, pi)** — shell lexer, unwrap, git subcommand classifier, `WordFile`
  - `w2a-core-base` (`owns: internal/core/{ids,status,loss,servers}/`) — **Fable (`ultra`)** — canonical IDs, unified `WorkStatus`/`JobStatus`, `Loss`, `ServerSpec`/`LeaseManager`
  - `w2a-core-route` (`owns: internal/core/{route,reach,capability}/`) — **Astra (`dev`, codex)** — `Resolved`, 5-value `Runner`, `Wire`, `LoginState` (+ `models`), `Inventory`, `Capability`
  - `w2a-core-meter` (`owns: internal/core/meter/`) — **Sonnet (`qa`, pi)** — `Usage`, `Spend` (micro-USD), 12-value `Budget`, `Limit`, `LimitHit`, `Context`, `Rollup`
  - `w2a-core-orch` (`owns: internal/core/{orch,driver,event}/`) — **Argon (`prod`, pi)** — `Run`, `Order`, `Stage`, `Step`, `Trace`, `Handback`, `Gate`, `Check`, hotplex `Driver` interface, typed hook events
  - `w2a-core-memo` (`owns: internal/core/memo/`) — **Sonnet (`dev`, pi)** — `Entry`, `Note`, `LinkRef`, `Op`, `Batch`, `NoteIndex`, `DocScope`
- **Wave 2B — Rank-2 `store` + Rank-3 `observe` (5 parallel lanes — 0 overlap, after 2A lands):**
  - `w2b-statefile` (`owns: internal/store/statefile/`) — **Sonnet (`dev`, pi)** — versioned JSON/JSONL + explicit schema & writer registry (R42)
  - `w2b-vault` (`owns: internal/store/vault/`) — **Opus (`qa`, pi)** — bbolt v1, AES-256-GCM + HKDF, keyring/env/cmd bootstrap, key rotation, `vault import`
  - `w2b-ledger` (`owns: internal/store/ledger/`) — **Sonnet (`prod`, pi)** — lock-free `UsageRow` (+ optional `tries`) JSONL, SQLite `ledger.db` WAL index, `Follower`
  - `w2b-observe-cost` (`owns: internal/observe/{price,budget,audit,telemetry}/`) — **GPT-6.1-Sol (`dev`, codex)** — effective-dated `price.Table`, `budget.Evaluate`, `audit.jsonl`, hook/dispatch telemetry
  - `w2b-usageimport` (`owns: internal/observe/usageimport/`) — **Argon (`qa`, pi) Sub-Orchestrator** → fans out 7 disjoint leaf files (`wire`, `claude`, `codex`, `copilot`, `gemini`, `opencode`, `pi`) across `{dev, qa, prod}` on Kimi/Sonnet
- **Wave 2 Live Gate:** `paths plans`, `vault init/set/get/rotate-key`, `ledger` append + WAL query, `graph check` = 0 violations. Review: Astra + Argon.

### Wave 3 — Feature 3: Providers, Reach, Routing & Tool Codecs (Rank 4 + Rank 6 non-dependent tools)
- **Plans:** `schema-access`, `schema-proxy-router`, `schema-rtk-skills-index`, `schema-workflows`
- **Pre-wave on `main`:** promote `github.com/google/jsonschema-go` to direct dep in `go.mod`; add `internal/assets/` defaults JSON/YAML files.
- **Wave 3A (6 parallel lanes — 0 overlap!):**
  - `w3a-prov-reg-auth` (`owns: internal/provider/{registry,auth}/`) — **Opus (`dev`, pi)** — registry defaults+overlay, `oauth`/`m2m`/`pat`/`key`/`cli`/`none`, PKCE, SP mint, token cache
  - `w3a-prov-inv` (`owns: internal/provider/inventory/`) — **Sonnet (`qa`, pi)** — `LoginState` (`models` + `routes`), `Served` cache, pure `Inventory` builder, `ReachError` classifier
  - `w3a-prov-routing` (`owns: internal/provider/routing/`) — **Astra (`prod`, codex) Sub-Orchestrator** → disjoint sub-worktrees for `{models, table, quota, slots, classify, pick}` (Sonnet/Sol across `dev`, `qa`, `prod`); pure explainable `pick.Plan`
  - `w3a-toolset-vendorcfg` (`owns: internal/tools/{toolset,vendorcfg}/`) — **Argon (`dev`, pi) Sub-Orchestrator** → disjoint sub-worktrees per vendor codec (`claude`, `codex`, `copilot`, `gemini`, `opencode`, `pi`) + TOML/JSONC/YAML splice transcoder
  - `w3a-shellwrap` (`owns: internal/tools/shellwrap/, cmd/rtkwrap/`) — **Sonnet (`qa`, pi)** — YAML rule files + `go generate` precompiled static table + `< 5 ms` `.rtkwrap` PATH shim
  - `w3a-skilldoc-instr` (`owns: internal/tools/{skilldoc,instruction}/`) — **GPT-6.1-Sol (`prod`, codex)** — `SKILL.md` typed stage blocks, stdlib `when`, `jsonschema-go` scenario runner, `lifecycle.yaml`, FTS5 instruction index + `bundle`
- **Wave 3 Live Gate:** `gateway resolve` JSON across all agents, byte-identical `vendorcfg` round-trips, `.rtkwrap` 40-command control set in `< 5 ms`, `skilldoc` replay scenarios pass, `graph check` = 0 violations. Review: Fable + Astra.

### Wave 4 — Feature 4 & Feature 6: Proxy Daemon + Web/Browser/PKI + Unified Memory Bank (Rank 5 + Rank 6)
- **Plans:** `schema-proxy-router`, `schema-memory-hooks`, `memory-codegraph-brain`, `schema-ops-cli-ui`
- **Wave 4A (5 parallel lanes — 0 overlap!):**
  - `w4a-proxy-dialects` (`owns: internal/proxy/{msg,dialect}/`) — **Astra (`dev`, codex) Sub-Orchestrator** → disjoint sub-worktrees for `msg`, `dialect/anthropic`, `dialect/openai`, `dialect/responses`, `dialect/gemini` (Sonnet/Opus across `dev`, `qa`, `prod`)
  - `w4a-proxy-core` (`owns: internal/proxy/{upstream,ladder,builtin,team,session,daemon}/`) — **Opus (`qa`, pi)** — try walker, streaming cancel/partial-settle, `mask.sock`, `/healthz`, `exehash` upgrade, injected `core/servers.LeaseManager`
  - `w4a-bank` (`owns: internal/bank/`) — **Argon (`prod`, pi)** — single shared `memory/` bank + co-primary `state/memory/memory.db` (`docs`, `entries`, `doc_scopes`, `links`, `entries_fts`, `candidates`), `[[wikilink]]` parser, repo-sectioned `MEMORY.md` generator, RRF + code-scoped `Recall`, `CheckStale(graph.Resolver)`
  - `w4a-tools-net` (`owns: internal/tools/{mcp,web,browser,pki}/`) — **Sonnet (`dev`, pi)** — MCP helpers, Tavily search, browser/WSL open, corporate CA/PKI
  - `w4a-cli-verbs` (`owns: internal/cli/verb_{vault,gateway,memory,index}.go`) — **GPT-6.1-Sol (`qa`, codex)** — thin CLI verb wiring for Waves 2–4
- **Wave 4 Live Gate:** `gateway proxy --serve` `/healthz` + same-wire byte-identical relay + Anthropic↔OpenAI translation + `mask.sock` + `UsageRow.tries`; `memory reindex` + repo-sectioned `MEMORY.md` + `memory stale` + `graph impact --with-notes`. Review: Fable + Argon.

### Wave 5 — Feature 7: Drivers & Dispatch Supervision (Rank 7 + Rank 8)
- **Plans:** `schema-drivers-runtime`, `schema-orchestration`
- **Pre-wave on `main`:** add `github.com/github/copilot-sdk/go` to `go.mod`.
- **Wave 5A — All 6 Drivers (100% parallel — 6 disjoint sub-worktrees under 1 Sub-Orchestrator!):**
  - **Sub-Orchestrator:** **Astra (`dev`, codex)** owns `internal/driver/registry/` (explicit constructor map) and fans out 6 isolated child worktrees simultaneously:
    1. `w5a-drv-claude` (`owns: internal/driver/claude/`) — **Sonnet (`dev`, pi)**
    2. `w5a-drv-codex` (`owns: internal/driver/codex/`) — **GPT-6.1-Sol (`qa`, codex)**
    3. `w5a-drv-copilot` (`owns: internal/driver/copilot/`) — **Sonnet (`prod`, pi)** (isolates Copilot SDK)
    4. `w5a-drv-gemini` (`owns: internal/driver/gemini/`) — **Argon (`dev`, pi)** (fixes 20% reliability: readiness probe, thinking progress, partial salvage)
    5. `w5a-drv-opencode` (`owns: internal/driver/opencode/`) — **Opus (`qa`, pi)** (fixes 25% reliability: warm `opencode serve` pool implementing `core/servers.LeaseManager`, tool-less leased sessions, reasoning progress, SSE reconnect)
    6. `w5a-drv-pi` (`owns: internal/driver/pi/`) — **Sonnet (`prod`, pi)** (RPC `handback` + `gate` tools, `/healthz` wait, `.rtkwrap` shim)
- **Wave 5B — Dispatch Runtime (`internal/dispatch/`, 4 parallel lanes — 0 overlap, after 5A lands):**
  - `w5b-exec` (`owns: internal/dispatch/exec/`) — **Opus (`dev`, pi)** — hop walker, `http` runner, stall/idle/deadline watchdogs, partial-output salvage, relay-wait child tracker, takeover
  - `w5b-live` (`owns: internal/dispatch/live/`) — **Sonnet (`qa`, pi)** — 0600 unix live socket, peer-uid check, 4-session cap, mid-run steering
  - `w5b-contract` (`owns: internal/dispatch/contract/`) — **GPT-6.1-Sol (`prod`, codex)** — contract state machine & limits
  - `w5b-tree` (`owns: internal/dispatch/tree/`) — **Sonnet (`dev`, pi)** — record reader, tree view, orphan reaper (`lost`), MCP chat server
- **Wave 5 Live Gate:** live one-shot + `--live` dispatches across all 5 agents + `pi` + `opencode serve` (tools on & off); cutoff partial-output control; relay-wait control. Review: Fable + Argon.

### Wave 6 — Feature 8: Flows, Plans, Lanes, Merge Train & Review Loop (Rank 9)
- **Plans:** `schema-orchestration`, `schema-workflows`, `schema-lanes-worktrees`, `schema-review-quality`
- **Wave 6A — 5 parallel lanes (0 overlap!):**
  - `w6a-order-wf` (`owns: internal/flow/{order,plan,workflow}/`) — **Astra (`dev`, codex)** — DAG scheduler, run log (`log.jsonl` + `status.json`), run-level resume ownership, YAML task-block plan parser, EGM workflow executor (RPC hand-back adapter, `fan_out`, `post_order`, `include`)
  - `w6a-lane-plumbing` (`owns: internal/flow/lane/{gitx,refs,seed,pool,gate,sweep}/`) — **Argon (`qa`, pi) Sub-Orchestrator** → 6 disjoint child worktrees on Sonnet/Sol across `{dev, qa, prod}` (git plumbing, atomic CAS refs, APFS/reflink CoW seed, pool, gate, sweep)
  - `w6a-coord` (`owns: internal/flow/coord/`) — **Sonnet (`prod`, pi)** — `Message`, `Claim`, `Ask`, `Failure`, audit queue
  - `w6a-review-diff` (`owns: internal/flow/review/diff/, internal/tools/analyze/`) — **GPT-6.1-Sol (`dev`, codex)** — diff slicer, `mdlint`, `planlint`
  - `w6a-cli-agents` (`owns: internal/cli/verb_{agents,plan,worktree,review}.go`) — **Sonnet (`qa`, pi)** — thin verb wiring
- **Wave 6B — 2 parallel lanes (0 overlap, after 6A lands):**
  - `w6b-lane-train` (`owns: internal/flow/lane/{lane,train}/`) — **Opus (`dev`, pi)** — high-level lane CRUD, Speculative Ladder Merge Train, non-blocking leader CAS, bisection, `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`
  - `w6b-review-loop` (`owns: internal/flow/review/loop/`) — **Astra (`qa`, codex)** — multi-round other-family review loop using `codegraph.Query{op: impact}`, strict `not_run` isolation, `refs/lanes-review/<patch>`
- **Wave 6 Live Gate:** `plan ready` on YAML task blocks, concurrent 2-lane `worktree land` via merge train, live other-family `review loop` on a real diff. Review: Fable + Argon.

### Wave 7 — Feature 9: Hooks & Slim `.hookd` Binary (Rank 10 + Rank 13)
- **Plans:** `schema-memory-hooks`, `memory-codegraph-brain`, `schema-rtk-skills-index`
- **No `safety` module (owner ruling).**
- **Wave 7A — Core + 7 Hook Modules (100% parallel via Sub-Orchestrator!):**
  - **Sub-Orchestrator:** **Argon (`dev`, pi)** owns `internal/hooks/core/` (lenient per-event typed parser, deterministic order, `composeInput`, panic/overrun fail-open) + `cmd/harness-hook/` (explicit wiring, no blank imports) and fans out 7 disjoint child worktrees across `{dev, qa, prod}`:
    1. `w7a-hk-rewrite` (`owns: internal/hooks/rewrite/`) — **Sonnet (`dev`, pi)** (`rtk-rewrite` + advise)
    2. `w7a-hk-guide` (`owns: internal/hooks/guide/`) — **Sonnet (`qa`, pi)** (`guidance-recall`, `guidance-path`)
    3. `w7a-hk-remember` (`owns: internal/hooks/remember/`) — **Opus (`prod`, pi)** (all 7 automated memory/brain hooks: `SessionStart`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse` auto-index `MEMORY.md`, `SubagentStart`, `Stop`/`PreCompact`, periodic `meditate`)
    4. `w7a-hk-spawn` (`owns: internal/hooks/spawn/`) — **GPT-6.1-Sol (`dev`, codex)** (`dispatch-effort`, `dispatch-stop`, `dispatch-handback`)
    5. `w7a-hk-filing` (`owns: internal/hooks/filing/`) — **Sonnet (`qa`, pi)** (`docs-placement`, `docs-plan` using `ResolvePlans`)
    6. `w7a-hk-claims` (`owns: internal/hooks/claims/`) — **Sonnet (`prod`, pi)** (`worktree-claim`, `worktree-claim-check`, `lane-land-queue`)
    7. `w7a-hk-mask` (`owns: internal/hooks/mask/`) — **Sonnet (`dev`, pi)** (output masking via `mask.sock` / `platform/redact`)
- **Wave 7 Live Gate:** `bin/.hookd` builds `<= 27 MiB`; replay recorded vendor event payloads per agent; `PostToolUse` on `memory/*.md` updates `memory.db` and regenerates repo-sectioned `MEMORY.md`; `graph check` = 0 violations. Review: Fable + Astra.

### Wave 8 — Feature 10: Ops, Statusline, Doctor, Editor Sync & TUI (Rank 11 + Rank 12)
- **Plans:** `schema-ops-cli-ui`, `schema-usage-budgets`
- **Wave 8A — 6 parallel lanes (0 overlap!):**
  - `w8a-ops-install` (`owns: internal/ops/{install,configure}/`) — **Opus (`dev`, pi)** — 3-binary build/codesign/install, `settings.json` hard rule 1, YAML-edit vault overlays
  - `w8a-ops-doctor` (`owns: internal/ops/doctor/`) — **Astra (`qa`, codex)** — composable read-only `Check` interface (`paths`, `vault`, `proxy`, `credentials`, `hooks`, `prompts`, `mcp`, `codegraph`, `memory`, `mask`)
  - `w8a-ops-status-usage` (`owns: internal/ops/{statusline,usage}/`) — **Sonnet (`prod`, pi)** — `< 50 ms` read-only statusline, `usage --cost` + `usage sync`
  - `w8a-ops-dbx` (`owns: internal/ops/databricks/`) — **GPT-6.1-Sol (`dev`, codex)** — `~/.databrickscfg` INI, PKCE + SP login, serving check, budget display
  - `w8a-ops-editors` (`owns: internal/ops/{vscode,desktop,remote}/`) — **Sonnet (`qa`, pi)** — VS Code/Desktop sync via `Inventory` + `vendorcfg`, SSH+tmux attach
  - `w8a-cli-tui` (`owns: internal/cli/{menu,tui,verb_ops.go}/`) — **Sonnet (`prod`, pi)** — stdlib ANSI TUI, interactive menu, remaining verb wiring
- **Wave 8 Live Gate:** `make install` installs 3 binaries cleanly; `claude-code doctor` green; `statusline` `< 50 ms`; `usage --cost` matches baseline; `graph check` = 0 violations; `graph readme --check` exits 0. Final deep review: Fable + Astra + Argon.

### Wave 9 (Optional / Nice-to-Have) — Feature 11: Tailscale Pairing (`internal/pair/`)
- **Plan:** [2026-12-04-schema-network.md](file:///Users/edotau/claude-code/plans/2026-12-04-schema-network.md) (Tailscale-only; built only after Waves 0–8 are live and stable).
- **Parallel lanes:** `w9-pair-proto` (`internal/pair/proto/`) + `w9-pair-server` (`internal/pair/server/`) + `w9-pair-web` (`internal/pair/web/`).
