# Plan: Master catalog merge, cross-catalog conflict resolutions and greenfield build order

Suggested slug: decisions

Date: 2026-12-04. Status: draft (listed in `plans/README.md` under "Still to come").

This document merges all 13 design catalogs in `plans/`, resolves every contradiction between them, lists every
high-impact owner decision in one place, and sets the end-to-end feature build order from an empty directory.
All entries obey [2026-12-04-rulings.md](2026-12-04-rulings.md): empty directory, no Go code ported, no tests until
each feature is finished, R40 no new restrictions, default to old behaviour expressed in new types when idle.

## 1. Cross-catalog conflicts resolved

Every place where two draft catalogs disagreed on a type, enum, package home or boundary, with the merged resolution:

| # | Conflict | Drafts that disagreed | Merged resolution |
| --- | --- | --- | --- |
| C1 | **Rank 0 name and total ranks** | `codegraph.md` (`kit`, ranks 0–12) vs `directory-structure.md` (`platform`, ranks 0–13, `observe` split to rank 3) | **`platform` at rank 0; ranks 0–13** (owner ruling, 2026-12-04; `codegraph.md` `layers.toml` updated to match) |
| C2 | **Multi-binary `cmd/` vs `reach = "next-lower"`** | `codegraph.md` (`cmd/**` `next-lower` -> `cli`) vs `Makefile` / `schema-rtk-skills-index.md` (`.hookd`, `.rtkwrap`) | Split `main` (`cmd/claude-code/**`, `next-lower`) and `main-slim` (`cmd/harness-hook/**`, `cmd/rtkwrap/**`, `any-lower`); `cmd/goanalyze` dropped (M2) |
| C3 | **Terminal UI helpers (`ansi`, `helptext`)** | Unplaced in drafts; caused 47 upward imports into `cli/ui/` in old repo | Pure formatting, tables, wrapping and `PrintSecrets` live at **rank 0 (`platform/ansi`, `platform/textx`)**; interactive TUI/menu stay in `cli` (rank 12) |
| C4 | **`Runner` enum values** | `schema-access.md` T2 (`cli`, `pi`) vs `schema-orchestration.md` §8.1 (`cli`, `pi`, `serve`, `sdk`, `http`) | **5 values in `core/route.Runner`:** `cli`, `pi`, `serve`, `sdk`, `http` (`auto` is request-only on `Overlay`) |
| C5 | **`Wire` enum values** | `schema-orchestration.md` (`serving`) vs `schema-access.md` / `schema-proxy-router.md` (`invocations`; `serving` is a `Surface`) | **`core/route.Wire`:** `anthropic`, `openai`, `responses`, `gemini`, `invocations`; `serving` is `provider.Surface` |
| C6 | **ID type homes & spellings** | `agentid.Agent`, `route.Provider`, `models.ModelID` vs `route.AgentID`, `ProviderID`, `ProfileID`, `LoginID`, `ModelID`, `RouteID` | All route IDs live in **`core/route`** (rank 1, stdlib only) with `*ID` suffixes (`AgentID`, `ProviderID`, `ProfileID`, `LoginID`, `ModelID`, `RouteID`) |
| C7 | **`WorkStatus` vs `JobStatus` spelling** | `schema-orchestration.md` (`running`, `passed`) vs `schema-memory-hooks.md` (`active`, `completed`) | **One status package `core/status`:** `WorkStatus` keeps `pending \| ready \| blocked \| running \| passed \| failed \| stopped \| skipped \| canceled` for runs/orders/stages/steps; `JobStatus` uses `pending \| running \| passed \| failed \| stopped` (retiring `active` and `completed` so `running` and `passed` mean the same thing everywhere, with `JobOutcome` carrying `changed \| unchanged \| fallback`) |
| C8 | **`Budget` enum home and values** | `schema-orchestration.md` (8 values in `orch`) vs `schema-usage-budgets.md` (12 values in `meter`) | **`core/meter.Budget`** (rank 1) with 12 values: `deadline`, `stall`, `idle`, `output`, `context`, `tokens`, `cost`, `turns`, `spend`, `children`, `depth`, `leaves` (legacy `contract` read-only); `Dispatch`/`Completion`/`Envelope` carry `budget` + `limit *meter.LimitHit` |
| C9 | **Proxy `reserve.go` claim** | `schema-access.md` ("budget reserve-then-release exists") vs `schema-usage-budgets.md` (`reserve.go` reserves proxy team slots) | Corrected in `schema-access.md`; money/token holds are `store/ledger.Hold` (`action: report` first, D6) |
| C10 | **Agent-independent model holds on `LoginState`** | `schema-access.md` (`routes[RouteID]` includes `AgentID`) vs `schema-proxy-router.md` D3 (429/unserved applies to all agents) | Add **`models map[ModelID]RouteState`** on `LoginState` beside `routes map[RouteID]RouteState` |
| C11 | **In-flight concurrency `Slot` vs `Claim`** | `schema-orchestration.md` (folded into `Claim`) vs `schema-proxy-router.md` (separate `slots.Slot`) | Keep **`slots.Slot`** separate from file/order/lane `Claim` (a slot is counted against concurrency limits; a claim is never counted) |
| C12 | **Proxy per-call log vs usage ledger** | `schema-proxy-router.md` (separate `calls/<day>/*.jsonl` or on ledger D4) vs `schema-usage-budgets.md` (`ledger.jsonl`) | **One append log:** add optional `tries []TrySummary` and `losses []loss.Loss` to `ledger.UsageRow` on `source: proxy` rows; no second per-request log |
| C13 | **Warm `opencode serve` pool layering** | Old repo hosted pool inside `proxy/server` (`driver/opencode <-> proxy/server` co-change weight 19); rank 5 cannot import rank 7 | Pool implementation lives in **`internal/driver/opencode` (rank 7)**; injected into the daemon via **`core/servers.LeaseManager` (rank 1)** from `ops`/`cli` |
| C14 | **Memory notes format, SQLite role & `[[wikilinks]]`** | `schema-memory-hooks.md` (SQLite primary, rejected wikilinks, v9→v10 migration) vs `rulings.md` + `directory-structure.md` (`memory/` native Claude Code layout, `[[name]]` links, no length split, hook-automated, greenfield) | Settled in **[2026-12-04-memory-codegraph-brain.md](2026-12-04-memory-codegraph-brain.md)** (owner, 2026-12-04): single shared `memory/` directory on disk (native frontmatter + `[[name]]` links, no length split); `state/memory/memory.db` (v1) is a co-primary store owning `doc_scopes` (`repo`, `project`, `keyword`), path tracking, typed code/orchestration `links` and repo-sectioned `MEMORY.md` projection; all upkeep hook-automated |
| C15 | **Blank-import registration** | Old repo `cmd/` uses `_ "..."` blank imports vs `survey-go-projects.md` (explicit constructors) | **Explicit constructors only** across drivers, codecs, schemas, hooks, and doctor checks; `graph check` reports local blank imports (report only) |
| C16 | **`PLANS_DIR` / `PLAN_DRAFTS_DIR` resolver** | Old `plans.Home` at 22 sites vs `rulings.md` single resolver (`<repo>/plans`, `<state>/drafts`) | Single function `platform/paths.ResolvePlans` used by CLI, hooks, launchers (`plansDirectory`), and doctor |

## 2. Consolidated owner decisions (blocking Phase 0/1 first)

Items marked **(default ready)** can proceed immediately under the owner's standing default rule ("retain old behaviour
in new structures") if the owner is idle; items marked **(needs owner yes)** touch R40 gates, data layout or scope.

### Blocking Feature 0 / Feature 1 (README, `layers.toml`, Codegraph)

- [x] **M1 — Approve the 14-layer directory structure (`0 platform` .. `13 cmd`)** in
  [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md) and `layers.toml` in
  [2026-12-04-codegraph.md](2026-12-04-codegraph.md) (including `main` + `main-slim` for the 3 binaries).
  **Approved (owner, 2026-12-04).** Ready for Feature 0 (`README.md` + `layers.toml` + `go.mod`).
- [x] **M2 — Keep 3 binaries (`claude-code`, `.hookd`, `.rtkwrap`) and fold Go complexity/comment checks into
  `claude-code graph check`.** **Approved (owner, 2026-12-04):** drops `cmd/goanalyze` and reuses `codegraph`'s
  `go/packages` and AST load (`schema-review-quality.md` D1).
- [x] **M3 — `graph check` exit behaviour (`codegraph.md` D3).** **Settled (owner, 2026-12-04):** report only
  (exits 0 unless `--exit-code`); never wired as a blocking gate in `make vet` or land (R40).

### Blocking later core features (Features 2–9)

- [x] **M4 — Vault leak closures (`schema-access.md` D2, D3, D8) & R40 gate choices.**
  **Settled (owner, 2026-12-04: "all of this no do not do any"):** no blocking gates or new restrictions anywhere:
  - D2: do NOT refuse out-of-scope `resolve --secret --profile` and do NOT remove `HARNESS_VAULT_KEY` from Claude
    children.
  - D3: label `Exposure: real_credential` on direct routes only; do NOT restrict direct routes.
  - D8: attribution claims `a` and `d` only (optional); no proxy enforcement.
  - `schema-workflows.md`: omit the `> 15 dirs` approval gate completely.
- [ ] **M5 — Usage ledger storage & billing (`schema-usage-budgets.md` D1, D2, D3, D4, D6).**
  - D1: `int64` micro-USD. D2: JSONL record + SQLite `ledger.db` index. D3: explicit `billing` per profile (fixing
    Databricks oauth mislabelled as `subscription`). D4: subscription `usd_micros = 0` + `shadow_micros`.
  - D6: **settled (owner, 2026-12-04)** — no holds gating (`D6 = a`, do not add spend-cap hold enforcement or
    tightening).
  *(default ready)*
- [ ] **M6 — Proxy codecs & call logging (`schema-proxy-router.md` D4, D5, D12).**
  - D4: embed `tries` on `ledger.UsageRow` (one append log). D5: build `anthropic` + `openai` codecs first, then
    `responses` + `gemini`. D12: move `/internal/opencode/retry` out of `proxy` to `run`/`flow`.
  *(default ready)*
- [x] **M7 — Memory scope (`memory-codegraph-brain.md` D1) and worktree ledger (`schema-lanes-worktrees.md` D2).**
  - Memory scope: **settled (owner, 2026-12-04)** — **single shared `memory/` bank** on disk (all files in one
    place); **SQLite (`state/memory/memory.db`)** holds the split/linking logic (`doc_scopes` tracking `repo`,
    `project`, `keyword` + path tracking + codegraph `links` — Markdown files are not the only source) and renders
    `MEMORY.md` in per-repo/project sections.
  - Worktree ledger: **approved (owner, 2026-12-04)** — stop writing Markdown files into `memory/worktrees/`; store
    receipts in the target repo's git refs (`refs/lanes/<lane>/{landed,ejected}`) plus
    `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`.
- [ ] **M8 — Workflow stage `when` parser & JSON Schema validation (`schema-rtk-skills-index.md` D7, D8, D10).**
  - D7: tiny stdlib `when` grammar (~120 lines, no CEL). D8: promote `google/jsonschema-go` to validate `*.schema.json`.
  - D10: `#### Step <parent>/<key>` prose headings for nested worker steps.
  *(default ready)*
- [ ] **M9 — `opencode serve` as default runner for all opencode stages (`schema-orchestration.md` D12).**
  Recommended: `serve` default for all opencode stages (including tool-less reviews once permissions-off leased
  session exists), `pi` for claude/codex on Databricks, `sdk` for copilot, `http` for `--tools=false`.
  *(default ready; aligns with opencode ruling)*
- [ ] **M10 — When tests begin per feature.**
  Per [2026-12-04-rulings.md](2026-12-04-rulings.md): zero tests while building each feature; owner is asked after
  each whole feature passes its live checks whether to add tests for it.

## 3. Complete greenfield feature build order

Each feature is built from the empty directory in downward-dependency order, verified by `go build`, `go vet`,
`claude-code graph check`, and live checks on real input (using `/Users/edotau/.claude` read-only as a realistic
corpus where helpful). Each feature brings its own edit-passed prompts (`rules/`, `skills/`, `agents/`).

| Feature | Target layers & packages | Plan(s) | Live verification milestone |
| --- | --- | --- | --- |
| **F0 — Layout record** | `README.md`, `layers.toml`, `go.mod`, `AGENTS.md`, `CLAUDE.md`, `Makefile` | `rulings`, `directory-structure`, `codegraph` | Owner approves tree before any `.go` file exists |
| **F1 — Codegraph** | `platform/{fsx,paths,proc}`, `core/graph`, `store/sqlite`, `tools/codegraph/{extract,layers,serve}`, `cli` (`graph`), `cmd/claude-code` | `codegraph` | `graph pkgs --root /Users/edotau/.claude` matches `go list` (1,305 edges); `graph check` 0 violations; `graph readme --check` exits 0; `graph serve --mcp` lists 11 tools |
| **F2 — Platform, Vault & Observe** | `platform/{textx,ansi,parallel,httpx,redact,shell,host}`, `core/{ids,status,route,meter,loss,servers}`, `store/{statefile,vault,ledger}`, `observe/{audit,price,budget,telemetry}` | `schema-platform-foundations`, `schema-usage-budgets` | `paths plans` prints `PLANS_DIR`/`PLAN_DRAFTS_DIR` + source; `vault init/set/get/rotate-key` round-trips; `ledger` appends & indexes with WAL; `graph check` 0 violations |
| **F3 — Provider, Reach & Routing** | `core/{reach,capability}`, `provider/{registry,auth,inventory,routing}`, `tools/{toolset,vendorcfg}` | `schema-access`, `schema-proxy-router` | `databricks login/check`, `gateway resolve <agent> --format json` prints explainable `RoutePlan` over closed `Inventory`; `vendorcfg` round-trips codex/claude/opencode configs byte-identically |
| **F4 — Proxy & Wire Codecs** | `proxy/{msg,dialect,upstream,ladder,builtin,team,session,daemon}`, `tools/web` | `schema-proxy-router`, `schema-access` | `gateway proxy --serve` passes `/healthz`, relays same-wire calls byte-identically, translates Anthropic ↔ OpenAI with loss reporting, records `UsageRow` + `tries`, serves `mask.sock` |
| **F5 — Shellwrap, Skilldoc & Instruction Index** | `tools/{shellwrap,skilldoc,instruction}`, `cmd/rtkwrap` | `schema-rtk-skills-index`, `schema-workflows` | `.rtkwrap` shim matches 40-command control set in < 5 ms; `skilldoc` parses & validates `bootstrap-contracts` workflow + `replay` scenarios; `index search` ranks sections |
| **F6 — Memory Bank & Unified Graph** | `core/memo`, `bank/`, `memory/MEMORY.md` + `state/memory/memory.db` (`doc_scopes`) bridged via `core/graph.Resolver` | `schema-memory-hooks`, `memory-codegraph-brain` | `memory reindex` indexes `memory/` + `[[wikilinks]]` + `doc_scopes`; `memory recall` returns code-scoped RRF hits; `memory stale` flags moved/deleted Go symbols; `graph impact --with-notes` joins notes |
| **F7 — Drivers & Dispatch Runtime** | `core/{driver,event,orch}`, `driver/{claude,codex,copilot,gemini,opencode,pi}`, `dispatch/{exec,live,contract,tree}` | `schema-drivers-runtime`, `schema-orchestration` | One-shot and live (`--live`) dispatches succeed across `claude`, `codex`, `copilot`, `gemini`, `opencode` (`runner: serve` including tool-less!), `pi` RPC; partial output kept on cutoff; relay waits on running children |
| **F8 — Flows, Plans, Lanes & Review** | `flow/{order,plan,workflow,lane,coord,review}`, `tools/analyze` | `schema-orchestration`, `schema-workflows`, `schema-lanes-worktrees`, `schema-review-quality` | `plan ready` decodes YAML task blocks; `worktree create/land` lands two concurrent lanes via speculative merge train; `review loop` runs other-family reviewers with codegraph impact + `not_run` isolation |
| **F9 — Hooks & Slim Hook Binary** | `hooks/{core,rewrite,guide,remember,spawn,filing,claims,mask}`, `cmd/harness-hook` (NO `safety` gate) | `schema-memory-hooks`, `memory-codegraph-brain` | `bin/.hookd` builds <= 27 MiB; replaying recorded event payloads matches expected `Decision` + `UpdatedInput`; `PostToolUse` auto-updates `MEMORY.md` and `memory.db` |
| **F10 — Ops, CLI, Statusline & Editor Sync** | `ops/{install,configure,doctor,statusline,usage,databricks,vscode,desktop,remote}`, `tools/{browser,pki}`, `cli/{menu,tui}` | `schema-ops-cli-ui`, `schema-usage-budgets` | `make install` installs 3 binaries/links; `doctor` runs all read-only checks (`doctor mask`); `statusline` renders in < 50 ms; `usage --cost` matches baseline totals |
| **F11 — Pairing (nice to have)** | `pair/` (listener, devices, proto, mobile web view, Web Push) | `schema-network` | Built only after core F0–F10 are stable; Tailscale `whois` + QR pairing |

## 4. Complete 140-package coverage check

Every package in `/Users/edotau/.claude` (140 Go packages, 323,816 non-test LOC, plus `mods/` and `container/`) is
accounted for across the plans in this folder:

| Old package area | Covered by plan(s) |
| --- | --- |
| `cmd/{claude-code,harness-hook,rtkwrap,goanalyze}` | `schema-platform-foundations`, `codegraph` (`layers.toml`) |
| `internal/platform/{paths,proc,textutil,parallel,httpx,redact,audit,vault,schemas,sqlite,clipboard,launchd,diag,nonet,permission}` | `schema-platform-foundations` |
| `internal/platform/{shell,rtkwrap}` | `schema-rtk-skills-index` |
| `internal/platform/{contract,severity,settings,tokenledger,mcpstdio}` | `schema-orchestration`, `schema-memory-hooks`, `schema-usage-budgets`, `codegraph` |
| `internal/assets` | `directory-structure`, `schema-rtk-skills-index`, `schema-access`, `schema-proxy-router` |
| `internal/routing/*` | `schema-access`, `schema-proxy-router` |
| `internal/proxy/*` | `schema-proxy-router`, `schema-platform-foundations` (`mask.sock`) |
| `internal/dev/codegraph` | `codegraph`, `memory-codegraph-brain` |
| `internal/memory/*` | `schema-memory-hooks`, `memory-codegraph-brain` |
| `internal/driver/*`, `internal/agent/*`, `mods/` | `schema-drivers-runtime`, `schema-orchestration`, `schema-workflows` |
| `internal/lanes/*`, `internal/dev/worktree/*` | `schema-lanes-worktrees`, `schema-orchestration` |
| `internal/dev/plans` | `schema-orchestration`, `schema-platform-foundations` (`PLANS_DIR`) |
| `internal/dev/review/*`, `internal/dev/{goanalyze,mdlint}`, `internal/hooks/{safety,quality}` | `schema-review-quality` |
| `internal/hooks/*` | `schema-memory-hooks`, `schema-rtk-skills-index`, `schema-review-quality`, `memory-codegraph-brain` |
| `internal/dev/{usage,transcript}` | `schema-usage-budgets`, `schema-ops-cli-ui` |
| `internal/cli/*`, `internal/dev/{doctor,setup,configure,databricks,desktop,preflight,scm,github,vaultdoc}`, `internal/remote/network/{browser,pki,remote}`, `internal/remote/websearch`, `container/` | `schema-ops-cli-ui` |
| `internal/remote/{egress,tailscale,network}` | `schema-network` (nice to have), `schema-ops-cli-ui` |
