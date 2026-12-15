---
scope: harness
---

# Upstream Lineage, Credits, and Canonical Vocabulary

Provenance of the architectures, schemas, and naming conventions combined into the `claude-code` harness, plus the
canonical vocabulary mapping used to keep flags, verbs, and Go types consistent across future work.

## Architectural Pillars and Upstream Credits

This harness is greenfield Go and TypeScript (`internal/`, `cmd/`, `skills/`, `mods/`) that combines ideas from four
primary upstream lineages and a set of Go agent/tooling projects surveyed on `2026-12-04`.

| Project / Author | License / Reference | Adopted Into Harness | Adapted or Changed Here | Harness Home |
| --- | --- | --- | --- | --- |
| **Elephant-and-Goldfish Model (EGM)** (Google) | Apache-2.0 — [egm-bootstrap/SKILL.md](https://github.com/google/elephant-goldfish-model/blob/main/skills/egm-bootstrap/SKILL.md) | Executable skill workflows (`skills/<name>/SKILL.md` + scenario fixtures), fresh-context leaf workers (`context: fresh`), `[file:symbol]`-cited `subtree_index` contracts (`Interface`, `Invariants`, `Side Effects`), doc-to-code drift filtering, and recording failed scouts/reviewers as `not_run` instead of zero findings | Numbered prose steps (`Step 0..5`) and runtime `is_worker` branching became authored `### Step <key>:` fenced YAML `Stage` blocks decoded and executed in Go; `sub_tree_root` unified into `subtree` | `internal/tools/skilldoc`, `internal/core/subagents`, `internal/ops/docsweep`, `skills/` |
| **Noodle & Brainmaxxing** (Lauren Tan) | MIT — [poteto/noodle](https://github.com/poteto/noodle), [poteto/brainmaxxing](https://github.com/poteto/brainmaxxing) | Baseline workflow `route` plus per-stage overrides, multi-stage worktree pipelines (`execute -> gate -> review -> land`), persistent `[[wikilink]]` Markdown notes (one topic per file), and automated consolidation passes (`reflect`, `meditate`, `dream`) | In-repo `brain/` (no frontmatter, `< 50`-line split rule, `orders.json`) became one cross-workspace `memory/` bank in native `MEMORY.md` + YAML frontmatter format, never split by length, hook-automated via `hooks/remember` with 1-hop `codegraph` recall; worktree landing uses lock-free git-ref CAS (`refs/lanes/*`) and speculative `git merge-tree --write-tree` merge trains | `internal/bank`, `internal/hooks/remember`, `internal/dispatch/lane`, [workflow.md](workflow.md), [memory.md](memory.md) |
| **AgenticGoKit** | [AgenticGoKit/AgenticGoKit](https://github.com/AgenticGoKit/AgenticGoKit) | Typed Go tool and concurrency shapes: `FunctionTool`, `ToolSpec`, `HandlerFunc`, `Registry` (single-flight `RegisterLazy`, middleware, TTL caching, concurrency caps), `Goroutines` / `ConcurrentAgent` / `Parallel` / `DAG` / `Loop` modes, `BoundedExecutor`, non-blocking coalescing `RunStream`, clone-on-handoff state isolation, and COW `WorkingMemory` (`ForkSession`/`CommitSession`) | Reimplemented greenfield in Go to supervise external vendor CLIs and RPC servers rather than an in-process LLM SDK; explicit constructor wiring only (blank-import `init()` registration is rejected by `graph check`) | `internal/core/capability`, `internal/tools/toolset`, `internal/workflow`, `internal/bank`, [core-concepts.md](core-concepts.md) |
| **TypeSafe System One & Atlas Agents** | [System One](https://docs.typesafe.ai/concepts/how-to-build-with-system-one), [agulli/atlas-agents](https://github.com/agulli/atlas-agents/blob/main/ch04_handoffs/online/dynamic_routing.py) | Go owns control flow and validation while narrow schema-constrained atomic primitives (`choice`, `score`, `noul`) run against loopback Open-Jev; static int8 WordPiece embedding cosine gates run before model classification | Strictly advisory and fail-open (R40); deterministic Go `if/then` rule tables operate on day one without requiring classifier availability | `internal/platform/jev`, `internal/platform/semroute`, [system-one.md](system-one.md), [routing-schema.md](routing-schema.md) |

### Targeted Go Ecosystem and Tooling Credits

| Project | Adopted Idea | Adapted Harness Home |
| --- | --- | --- |
| [rtk-ai/rtk](https://github.com/rtk-ai/rtk) & `snip` | Compact shell output filtering and declarative filter rule pipelines | `cmd/rtkwrap`, `internal/tools/shellwrap` (`< 5 ms` compiled Go rule tables + S3 uncut-raw guarantees; `go test` always raw) |
| [badlogic/pi-mono](https://github.com/badlogic/pi-mono) (`pi`) | One-shot RPC leaf execution with typed `gate` and `handback` tools | `internal/driver/pi`, `mods/shared/pi*.ts` (`--runner pi`; strictly a `runner`, never an `agent`; Go-owned strict `models.json` + `IPCMux` over `CLAUDE_CODE_PI_IPC_SOCK`) |
| `zenflow` | Atomic per-step run checkpoints, two-phase mailbox reads, declarative conditions and retries | `internal/dispatch/coord`, `internal/workflow` (extended with cross-process run lease/takeover exclusion) |
| `Orca` | Separate `Order`/`Stage`/`Step` vs `Dispatch` attempt records; gates blocking only held steps (`holds: [...]`) | `internal/core/subagents`, `internal/workflow` |
| `gleann` | Confidence-tiered call graph edges (`exact` > `extracted` > `inferred` > `ambiguous`) and offline `go/packages` `implements` edges | `internal/core/graph`, `internal/tools/codegraph`, [codegraph.md](codegraph.md) |
| `graymatter` | Reciprocal Rank Fusion (`k = 60`, keyword + vector + recency) that degrades cleanly without an embedder | `internal/bank` |
| `hotplex` & `ferro-labs/ai-gateway` | `subagents.Driver.Start` returns a `SessionHandle` (`Events`, `Steer`, `Cancel`, `Wait`, `Close`) | `internal/driver/*`, `internal/provider/*` |
| `otellix`, `agent-sdk-go`, `web-researcher-mcp`, `GoModel`, `crewai-go`, `routex` | Reserve-then-settle `meter.Budget`, classified `Retry-After` holds, rendezvous-hashed session affinity, declaration-ordered fan-in slots, and dependents-only failure with sliding-window restart budgets | `internal/observe/budget`, `internal/provider/routing`, `internal/platform/parallel`, `internal/dispatch/exec` |
| Apache Airflow | DAG `trigger_rule` semantics (`none_failed`, `all_success`, `none_failed_min_one_success`, `all_done`, `one_failed`; the harness adds `one_failed_eager`, `first_success`, `quorum`) and XCom-style spill files | `internal/workflow` (`CODEMODE_DEPS_FILE` when serialized upstream outputs exceed 16 KiB) |

## Adapted Vocabulary and Schema Mapping

Use the canonical harness name in every new CLI verb, flag, YAML skill input, JSON schema, and Go type.

### Workflows, Subtrees, and Evals

| Upstream or Legacy Term | Harness Canonical Name | Go Type / CLI / YAML Surface | Adaptation and Disambiguation Rule |
| --- | --- | --- | --- |
| EGM `path` + `sub_tree_root` | `subtree` / `subtree_roots` | `--subtree`, `[subtree...]`, `inputs.subtree`, `docsweep.ScopeIn.Subtree`, `ScopeOut.SubtreeRoots`, `Slice.Dir`, `Slice.Input["subtree"]` | One spelling covers both target root scope and per-slice partition root; never add `sub_tree_root` |
| EGM `worker-return.schema.json` `subtree_index` | `subtree_index` | `subagents.Handback.SubtreeIndex` (`[]subagents.SubtreeEntry`, `json:"subtree_index,omitempty"`) | Preserved verbatim with `[file:symbol]` citations; folded into `docsweep.report` stale filtering |
| EGM `is_worker` + `### Step 0..5` prose | `performer` + authored `StageKey` | `performer: root\|worker\|scout`, `### Step <key>:` fenced YAML `skilldoc.Stage` | Eliminates prose branching and step-renumbering drift |
| EGM `test_scenarios.yaml` (regex-only) | `scenarios.yaml` | `skilldoc.ScenarioFile` (`step`, typed `input`, `schema_valid`, `field`, `not_run`, `claude-code workflow eval`) | Deterministic step-level replay and schema validation in Go |
| EGM `egm-drift-report` | `docsweep.report` | `claude-code clean --doc-sweep` (no `doc-sweep` verb), `workflow.DocSweepProgram`, `internal/ops/docsweep`, `CLAUDE_CODE_DOC_SWEEP` | Filters stale/trivial removed comments and `subtree_index` claims against live AST/`codegraph` before writing `[TAG]` reports to `memory/reports/` |
| Noodle `orders.json` / Zenflow `dependsOn`, `condition`, `maxConcurrency` | `SKILL.md` frontmatter + stage keys | `route:`, `needs:`, `when:`, `over:`, `holds:`, `parallel:`, `loop:` (`skilldoc.Doc`) | One Markdown+YAML file holds prompt prose and machine-decoded stage contract |

### Graph Traversal vs Routing Failover (Collision Boundary)

| Upstream or Legacy Term | Harness Canonical Name | Go Type / CLI / YAML Surface | Adaptation and Disambiguation Rule |
| --- | --- | --- | --- |
| Graph traversal `--hops` | `depth` (`--depth`) | `graph.Query.Depth`, `graph impact\|callers\|callees\|dependents\|dependencies --depth`, `clean --doc-sweep --depth`, `workflow.Engine.MaxDepth` | `depth` is always graph, tree, or subworkflow traversal distance (`0` = seeds only in `doc-sweep`; `0` = unbounded in `graph` CLI) |
| Model token limits | `context_window`, `max_output` | `models.ModelMeta`, `route.Resolved`, `doctor model-windows` | Prompt and reply limits in tokens, not `max_output_bytes`; `fixed_effort` is a catalog fact, not an effort level |
| Provider failover steps | `hops` | `route.RoutePlan.Hops`, `plan.hops`, `internal/proxy/ladder` | `hops` is reserved exclusively for ordered provider/profile routing failover tries (`lead`, `pin`, `sibling`, `agent`, `overflow`, `local`) |
| Vendor CLI vs execution transport | `agent` vs `runner` | `agent`: `claude`, `codex`, `copilot`, `gemini`, `opencode`; `runner`: `cli`, `serve`, `pi`, `sdk`, `http` | `pi` is always a `runner`, never an `agent`; `coworker` is a pooled worker process (`coworker:<tag>`), never an agent |
| Route-prefixed model strings (`provider/model`) | `provider`, `profile`, `model`, `pool`, `tier`, `fallback` | `route.Overlay`, `route.Resolved`, `--pool`, `--tier`, `--fallback` | `model` is always a plain ID with no route prefix; routing dimensions stay orthogonal |

### Memory, Plans, Lanes, and Vault

| Upstream or Legacy Term | Harness Canonical Name | Go Type / CLI / YAML Surface | Adaptation and Disambiguation Rule |
| --- | --- | --- | --- |
| Noodle/Brainmaxxing `brain/`, `brain/index.md`, `< 50`-line split | `memory/`, `memory/MEMORY.md` | `claude-code memory` (`recall`, `remember`, `update --reflect\|--dream`, `meditate`, `stale`, `archive`, `graph`), `internal/bank` | Native `MEMORY.md` layout + YAML frontmatter + `pkg:`/`file:`/`sym:` links; notes are never split by length (owner ruling, 2026-12-04) |
| Noodle `brain/plans/<id>-<slug>/` | `PLANS_DIR` & `PLAN_DRAFTS_DIR` | `paths.ResolvePlans` (`claude-code paths plans`), `plans/<repo>/YYYY-MM-DD-<slug>.md`, `plans/<repo>/drafts/`, `plans/<repo>/handoffs/` | One resolver across CLI, hooks, and launchers; a draft leaves `drafts/` only under its final dated name |
| Worktree lockfiles / ad-hoc branches | `lane` | `~/worktrees/<repo>/<lane>`, `claude-code worktree`, `internal/dispatch/lane`, `refs/lanes/<lane>/*`, `refs/land-queue/<target>/*` | Lock-free git-ref CAS state machine and speculative `git merge-tree --write-tree` merge train |
| Legacy `secrets`, `secrets-out`, `doctor secrets` | `vault` & `mask` | `internal/store/vault`, `state/vault-v1.db`, `claude-code vault`; `internal/hooks/mask`, `internal/platform/redact`, `doctor mask` | `vault` is the sole store name (holds credentials, env, overlays); `mask` is output redaction; `secret` refers only to a single sealed value (`@secret:<NAME>`) |
| Dynamic TS `registerProvider` chat catalogs or `~/.pi/agent/auth.json` | Go `models.json` + `"harness-ops"` + `mask.sock` `/vault/seal` | `pi.BuildPoolModelsJSON`, `(*pi.Pool).UpdateModels`, `mods/shared/pi*.ts` (`CLAUDE_CODE_PI_IPC_SOCK`), `configure login --provider --profile --remote --peers` | Chat models stay strictly Go-owned in `models.json`; TS registers only the isolated R40 `"harness-ops"` classifier; credentials seal directly into `vault-v1.db` or push via `remote.PushVaultEntries` stdin |

### Hooks, Gates, and Retired Surfaces

| Upstream or Legacy Term | Harness Canonical Name | Go Type / CLI / YAML Surface | Adaptation and Disambiguation Rule |
| --- | --- | --- | --- |
| Fan-out collector checks | Folded-tree gate | `internal/agents/gate.go` (`treeGate`), `lane.Consolidate`; `doctor smoke` exercises fan-out | Repository markers select formatting and Go checks independently; this is not a hook gate |
| Legacy `safety-scan` & blocking tool gates (`AegisFlow`, `cynative`, `goai`, `snip` hash-pinning) | `scan` (sole gate; R40) | `internal/hooks/scan`, [scan.md](scan.md) | `scan` is the only `PreToolUse` deny/ask gate; every other hook or check reports and exits 0 unless `--exit-code` is explicitly requested |
| Blank-import `init()` plugin registration (AgenticGoKit) | Explicit constructor wiring | `cli.DefaultApp`, `internal/cli/workflow_builtins.go`, `cmd/hookd` | Enforced by `claude-code graph check` (`blank_import` finding) |
| Legacy custom slash commands (`/plan`, `/memory`, `/review`, `/graph`, `/brainstorm`, `/review-loop`, `/discover-models`) | Retired | `skills/<name>/SKILL.md`, `mods/`, `claude-code <verb>` | Keeps built-in host slash commands unshadowed |

## Canonical Verb and Flag Guardrails (Extend Before Adding)

Per `rules/principles.md` (Extend before adding), evaluate the existing verb, skill, hook, and flag catalog before
introducing a new name.

### Existing Top-Level CLI Verbs (`internal/cli/root.go`)

| Tier | Registered Verbs |
| --- | --- |
| **Owner-facing verbs** | `<agent>` (`claude`, `codex`, `copilot`, `gemini`, `opencode`), `anthropic`, `agy`, `desktop`, `vault`, `gateway`, `databricks`, `usage`, `chatroom`, `doctor`, `install`, `configure`, `storage`, `remote`, `network`, `clean`, `tailscale`, `completion` |
| **Hidden agent and workflow verbs** | `ctx`, `graph`, `index`, `memory`, `paths`, `plan`, `review`, `workflow`, `worktree`, `statusline`, plus `agents` dispatch verbs |

A command has one name: no top-level shorthand for an `agents` subcommand and no second spelling. Retired on
2026-12-15, with the name that stays:

| Retired | Use |
| --- | --- |
| `ask`, `dispatch` (top level), `agents ask` | `agents dispatch` |
| `agents msg` | `chatroom` (also `agents chatroom`, which takes `--peer`) |
| `agents tree` | `agents dashboard --tree` |
| `agents migrate` | `agents copy` |
| `agents failures record\|resolve` | `agents failures report\|done` |
| `doctor secrets`, `doctor --failures` | `doctor vault`, `agents failures` |
| `tailscale --machines` | `remote machines` |
| `doc-sweep [run\|scan]`, `review simplify --doc-sweep` | `clean --doc-sweep [--dry-run]` |
| `gateway ultra-rotate --peek` | `gateway ultra-rotate --dry-run` |
| `memory search` | `memory recall` |
| `network search` | `network websearch` |
| `plan paths` | `paths plans` |
| `review loop` | `review run` |
| `theme statusline`, `menu --pick` | `statusline`, `--menu` |
| `vault fetch`, `vault ... --path` | `vault pull`, `vault ... --vault` |
| `worktree list\|clean\|wave` | `worktree status\|sweep\|run` |

### Standard Parameter Vocabulary

Reuse these canonical flag and JSON field names across new verbs, skills, and builtins:

| Concept | Canonical Flag / Field | Do Not Introduce |
| --- | --- | --- |
| Target directory/file scope or partition root | `--subtree` / `subtree`, `subtree_roots` | `sub_tree_root`, `dir_root`, `target_tree` |
| Graph, tree, or recursion traversal distance | `--depth` / `depth` | `--hops`, `--levels`, `--radius` |
| Provider/profile routing failover tries | `hops` (`RoutePlan.Hops`, `plan.hops`) | `depth`, `retries` (for route failover) |
| Git diff target seed | `--diff` / `diff` | `--range`, `--git-diff` |
| Target git branch for landing/collector | `--target` / `target_branch` | `--base-branch`, `--dest` |
| Checkout or working directory | `--root` / `--workdir` (`root`, `worktree_dir`) | `--repo-dir`, `--cwd`, `--repo` for a path (`--repo` is a repository name, as in `memory --repo`) |
| Concurrency / lane cap | `--max-lanes` / `max_lanes`, `--max-parts` | `--workers`, `--threads` |
| Output serialization | `--format` (`text\|tree\|json\|stream`) | `--json`, `--output-format` |
| Non-mutating preview | `--dry-run` / `dry_run` | `--preview`, `--peek`, `--check-only`, `--scan` |
| Review severity threshold | `--bar` / `bar` | `--level` (graph grouping only) |
| Switch a default-on behaviour off | `--no-<thing>` | a paired `--<thing>=true\|false` or `--include-<thing>` |
| Concurrent steps in one run | `goroutines` (`run_goroutines`, `--mode goroutines`); `dag-flow` and `/dag` are the flow under it, `single agent` or `subagent` | `1-thread`, `DAG call`, `futures`, `run_dag` |
| Inline bytes returned to a model | `max_output_bytes` (`ctx_execute`, `run_goroutines`) | `preview_bytes`, `output_limit` |
| Custom memory report label | `--tag` / `tag` | `--label`, `--category-tag` |
| Credential/env storage vs output redaction | `vault` vs `mask` | `secrets`, `keystore`, `redact-hook` |
| Agent CLI vs execution transport | `agent` vs `runner` | `coworker` or `pi` as an agent |
| Direct-to-vault & Tailscale login | `configure login --provider --profile --remote --peers` | new top-level login verb, `~/.pi/agent/auth.json`, argv secrets |
