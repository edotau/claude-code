---
scope: harness
---

# Unified Routing Schema, Agent Typing, and Workflow Architecture

Reference specification uniting three architectural pillars — **TypeSafe System One**, **Noodle declarative stage
routing**, and **AgenticGoKit composable Go concurrency** — with our five typed external agents
(`agents/*.md`) and the registry, model catalog and route planner.

Related references: [core-concepts.md](core-concepts.md), [lineage-and-vocabulary.md](lineage-and-vocabulary.md),
[providers.md](providers.md), [system-one.md](system-one.md), [workflow.md](workflow.md), [agents.md](agents.md),
[setup.md](setup.md), [layers.md](layers.md).

---

## 1. Design Invariants

- **Separate inputs, one route.** The registry supplies providers, profiles and agent bindings. The catalog supplies
  model facts. The routing table supplies preferences; inventory determines what a login actually serves.
- **Resolve before launch.** `route.Overlay` is a request. Each `route.Hop` carries a `route.Resolved` target.
  `subagents.LaunchSpec.Route` carries that target, not a copy of the registry or a workflow stage.
- **Runners do not fork the schema.** `cli`, `pi`, `serve`, `sdk`, and `http` are execution adapters over the same
  constructed row. Wrapping `opencode` middle coordination over `pi` leaf execution consumes the same row contract
  rather than adding a parallel routing format.
- **Credentials stay by reference only.** Schema documents hold vault secret names (`secret_ref`, `client_id_ref`,
  `client_secret_ref`) or command templates (`auth_command`, `account_command`), never raw credential bytes.

---

## 2. Three Core Architectural Pillars

| Pillar | External Source | Core Principle | Harness Go Packages |
| --- | --- | --- | --- |
| **TypeSafe / System One** | [How to Build with System One](https://docs.typesafe.ai/concepts/how-to-build-with-system-one), [Advanced Structure](https://docs.typesafe.ai/primitives/advanced) | Go owns deterministic control flow, validation, and concurrency; models answer narrow, schema-constrained atomic questions (`Choice`, `Score`, `Noul`) over decomposed JSON state | `internal/platform/jev`, `internal/assets/decisions/defaults.json`, [system-one.md](system-one.md) |
| **Noodle Routing & Pipelines** | [Model Routing](https://poteto.github.io/noodle/cookbook/model-routing.html), [Multi-Stage Pipeline](https://poteto.github.io/noodle/cookbook/multi-stage-pipeline.html), [noodle repo](https://github.com/poteto/noodle/tree/main) | Baseline default route plus per-stage overrides; sequential stages (`execute -> gate -> review -> land`) share one worktree while independent orders run concurrently | `internal/tools/skilldoc`, `internal/workflow`, `internal/dispatch/lane`, [workflow.md](workflow.md) |
| **AgenticGoKit Concurrency** | [v1beta/workflow.go](https://github.com/AgenticGoKit/AgenticGoKit/blob/master/v1beta/workflow.go), [agents/parallel.go](https://github.com/AgenticGoKit/AgenticGoKit/blob/master/internal/agents/parallel.go) | Unified `Goroutines`, `ConcurrentAgent`, `Parallel`, `DAG`, and `Loop` modes with explicit exit reasons, non-blocking streams, and clone-on-handoff state isolation | `internal/workflow`, `internal/platform/parallel`, `internal/bank` |

For full upstream credits (including EGM `elephant-goldfish-model` and Go survey projects), adapted schema mappings,
and verb/flag guardrails, see [lineage-and-vocabulary.md](lineage-and-vocabulary.md).

### Pillar 1 — TypeSafe / System One (Code Owns Control Flow)

TypeSafe contrasts three software architectures:

- **Traditional software:** deterministic decision trees over reliable primitives; breaks on unstructured text.
- **Open-ended LLM agents:** models choose their own next step in a while loop; each loop adds drift risk.
- **AI-powered software:** Go code owns state transitions, schema validation, retries, and side effects; models are
  invoked only at bounded decision points with typed inputs and outputs.

How the harness applies this strategy across routing and workflows:

- **Structured state and contrastive criteria:** pass nested JSON structs, reference fields by backticked paths, and
  give every option identical keys (`what`, `not_for`, `examples`) so judgments are directly comparable.
- **Independent parallel evaluation:** send independent atomic questions in one batch (`client.Ask`) over a single
  prefix-cached `state`, then compose calibrated probabilities in Go (`NoulBand`, `TopProb`, `Margin`).
- **Fail-open determinism (R40):** routing checks, guard rails, and Jev decisions live in Go against typed structs
  ([overlay.go](../../internal/core/route/overlay.go), [resolved.go](../../internal/core/route/resolved.go)); a
  missing Jev service falls back cleanly to heuristic/static routing without blocking execution.

### Pillar 2 — Noodle (Declarative Stage Routing and Multi-Stage Pipelines)

Noodle separates **what a stage does** (skill + worktree) from **which model row executes it**:

- **Baseline default plus stage override:** a workflow declares a default route (`doc.Front.Route`, mirroring Noodle's
  `[routing.defaults]`), and individual stages (`skilldoc.Stage.Route`, mirroring `orders[].stages[]`) override only
  the fields that differ (`agent`, `provider`, `profile`, `model`, `runner`, `tier`, `effort`). Tier entries
  (`table.TierEntry`) also carry optional `profile` and `effort` alongside `agent`, `provider`, `model`, and `runner`.
  Mechanical stages use `fast` (`low`), implementation uses `standard` (`medium`), and cross-family review or design
  uses `deep` or `frontier` (`high`).
- **Sequential within an order, concurrent across orders:** inside one order, stages run in sequence over the same
  linked git worktree (`internal/dispatch/lane`); a failed gate stops downstream stages. Across independent orders or
  `graph split` slices, `workflow.BoundedExecutor` runs up to `max_concurrency` lanes in parallel and lands them through
  the lock-free merge train (`internal/dispatch/lane`).
- **Pools and rotation as row iteration:** once every valid `(provider, profile, agent, model)` cell has an identical
  row payload, a rotation pool or multi-model verification sweep walks saved rows one at a time without altering stage
  logic or driver signatures.

### Pillar 3 — AgenticGoKit (Composable Go Concurrency and Clone Isolation)

AgenticGoKit provides the Go struct and concurrency model adapted into `internal/workflow`:

- **Execution modes behind one engine:** `Goroutines` (`GoroutinesOrchestrator`, `ConcurrentAgent`), `Parallel`
  (`ParallelAllMustPass`, `ParallelFailFast`, `ParallelBestEffort`), `DAG`, and `Loop` share `workflow.Engine`
  ([engine.go](../../internal/workflow/engine.go))
  and return `RunReport` / `StageReport` with explicit loop termination (`status.LoopExit`: `max_iter`, `until`,
  `unchanged`, `stage_failed`, `error`, `canceled`, mirroring `IterationExitReason`).
- **Clone-on-handoff state isolation:** mirroring `ParallelAgent`
  (`initialState.Clone()` per goroutine under `sync.WaitGroup` + `context.WithTimeout` with mutex-guarded merges):
  - Registry lookups return deep clones (`ProviderSpec.Clone`, `ProfileSpec.Clone` in
    [model.go](../../internal/provider/registry/model.go)).
  - `workflow.TierAbilities.AbilityPlans` builds a new slice for the selected runner
    ([roles.go](../../internal/workflow/roles.go)).
  - `parallel.Map` bounds fan-out goroutines while `bank.WorkingMemory` isolates concurrent slices via copy-on-write
    `ForkSession` and `CommitSession`.
  - `Engine.RunStream` decouples producers from slow UI or CLI readers through a coalescing non-blocking sink.

---

## 3. Routing documents and resolved hops

### 3.1 Registry, catalog and routing table

Each document has its own `schema` version and vault overlay. The links below point to the checked-in schemas.

| Document | Fields besides `schema` | Reader |
| --- | --- | --- |
| [providers](../../internal/assets/providers/providers.schema.json) | `providers` keyed by provider ID | `registry.Load` |
| [models](../../internal/assets/models/models.schema.json) | `models` array, optional `aliases` map and `cli_aliases` array | `models.LoadJSON` |
| [routing](../../internal/assets/routing/routing.schema.json) | `pool`, `classifier`, `fallback`, `tiers`, `pins`, `fallbacks`, `runner_defaults`, `agent_pools`, `cursor`, `subscription`, `principal` | `table.LoadJSON` |

[registry/load.go](../../internal/provider/registry/load.go) defines the canonical provider document.
`registry.MarshalOverlay` writes this form, not the compatibility fields of the in-memory specs.

| Object | JSON fields |
| --- | --- |
| Provider and profile | `id`, `pools`, `surface`, `endpoint`, `auth`, `billing`, `model_naming`, `disabled`, `models`, `agents`, `options` |
| Provider only | `name`, `wire`, `gateway_endpoint`, `model_aliases`, `last_resort`, `profiles` |
| Profile only | `provider`, `account` |
| `endpoint` or `gateway_endpoint` | `host`, `base_url`, `wire_paths`, `http_version`, `headers_add`, `headers_drop` |
| `auth` | `kind`, `header`, `prefix`, `secret_ref`, `client_id_ref`, `client_secret_ref`, `auth_command`, `account_command`, `m2m`, `u2m`, `pat` |
| `auth.m2m` | `client_id`, `client_secret_ref`, `source_section`, `disabled` |
| `auth.u2m` | `client_id`, `secret_ref`, `group_id`, `login_hint`, `browser_profile`, `redirect_port`, `scopes`, `disabled` |
| `auth.pat` | `secret_ref`, `disabled` |
| `model_naming` | `served_template`, `version_separator`, `model_wires` |
| Binding in `agents` | `agent`, `label`, `group`, `pools`, `runners` (`default`, `allowed`), `via_proxy`, `env_set`, `env_unset`, `cli_flags`, `abilities` |

Provider and profile `models` are lists of strings. Model facts live in the separate catalog, not under `agents`.
[ModelMeta](../../internal/provider/routing/models/catalog.go) has flat fields. The schema requires `id`, `family`,
`wire`, `reasoning` and a positive `context_window`. Optional fields are `tier`, `max_output`, `thinking`,
`schema_drop`, `min_effort`, `no_store`, `fixed_effort`, `content_parts`, `text_calls` and `aliases`.
A `cli_aliases` row requires `name`, `agent`, `model`, `also` and `pass`.

```json
{
  "schema": 1,
  "models": [
    {
      "id": "gpt-5-5",
      "family": "gpt",
      "tier": "standard",
      "wire": "responses",
      "context_window": 922000,
      "max_output": 128000,
      "reasoning": true,
      "min_effort": "low",
      "fixed_effort": true
    }
  ]
}
```

`fixed_effort` prevents mid-conversation effort changes in Pi's Responses configuration. It is not a route selector.

### 3.2 Request and resolved route

[Overlay](../../internal/core/route/overlay.go) accepts `agent`, `provider`, `profile`, `account`, `auth`, `surface`,
`model`, `runner`, `tier`, `effort`, `pool`, `fallback`, `direct` and `env`. The planner returns a
[RoutePlan](../../internal/core/route/plan.go). Here is an example `hops[].route` for a verified serving cell:

```json
{
  "agent": "claude",
  "provider": "databricks",
  "profile": "prod",
  "login": "databricks·prod",
  "auth": "m2m",
  "model": "claude-sonnet-5-5",
  "served": "databricks-claude-sonnet-5-5",
  "wire": "anthropic",
  "runner": "pi",
  "surface": "serving",
  "tier": "standard",
  "context_window": 1000000,
  "max_output": 128000,
  "via_proxy": true,
  "direct": false,
  "exposure": "proxy"
}
```

[Resolved](../../internal/core/route/resolved.go) also accepts `cli_model`, `effort`, `endpoint` (a string),
`endpoint_spec`, `auth_spec`, `model_naming` and `agent_binding`. `auth` names the principal, not its configuration.
`context_window` and `max_output` are prompt and reply token limits; unknown limits are zero and omitted in JSON.

### 3.3 Inventory and pool selectors

`claude-code gateway models` shows listings. Multiplying profiles by models does not count available routes:
login health, agent bindings, verified surfaces, quota and slots also matter. Preview a plan with
`claude-code gateway resolve claude --pool databricks --tier standard --format json`.

An explicit pool drops the pin. [planner.inPool](../../internal/provider/routing/pick/score.go) filters candidates
before other eligibility checks:

| Pool | Candidates |
| --- | --- |
| `auto` | Non-gateway rows; gateway rows for an explicit gateway or profile, or Gemini on the Gemini family |
| `native` | Anthropic, OpenAI and Google, excluding gateway rows |
| `databricks` | Workspace and named pool rows, including verified serving and gateway surfaces |
| `ai-gateway` | AI Gateway only |
| `claude` | Claude family on Anthropic or Databricks; gateway requires explicit selection |
| `hybrid` | OpenCode or Copilot on Databricks, GitHub or Magnitude; gateway requires explicit selection |
| `manual` | No additional `inPool` filter; name a manual-only profile explicitly |

---

## 4. Provider-Agnostic Endpoint Mapping and Bidirectional Proxy Routing

### 4.1 Why Endpoint Templates Are Harness Data, Not Provider Code

Multi-provider clients (`opencode`, `pi`, `copilot`) stay reusable across dozens of models because they reduce every
provider to one wire shape:

- **`pi` (`internal/driver/pi/config.go`):** writes one `models.json` entry (`baseUrl`, `api`, `apiKey: "$ENV"`,
  `models: [{id, contextWindow, maxTokens, reasoning, compat}]`) and normalizes trailing dialect suffixes.
- **`opencode` (`internal/dispatch/launch/env.go`):** builds an OpenCode v2 `OPENCODE_CONFIG_CONTENT` object
  (`@opencode/ai/providers/{anthropic-compatible,openai-compatible,openai-compatible-responses,google}`,
  `env: ["CLAUDE_CODE_DISPATCH_TOKEN"]`, `settings: {baseURL}`, `models: {<id>: ...}`).
- **`copilot` (`internal/dispatch/launch/env.go`):** receives `COPILOT_PROVIDER_BASE_URL`, `COPILOT_PROVIDER_TYPE`,
  `COPILOT_PROVIDER_WIRE_API`, `COPILOT_MODEL`, `COPILOT_PROVIDER_BEARER_TOKEN` and the catalog's
  `COPILOT_PROVIDER_MAX_PROMPT_TOKENS` / `COPILOT_PROVIDER_MAX_OUTPUT_TOKENS`. The type follows the wire:
  `anthropic` without a wire API for Anthropic, `openai` + `responses` for Responses, `openai` + `completions` otherwise.
  SDK dispatches copy the same values into `sdk.ProviderConfig`. The proxy leads every context-class error with
  `prompt is too long`, the phrase Copilot and Claude Code compact and retry on.

Our harness uses the same principle in [endpoint.go](../../internal/provider/registry/endpoint.go) and
[caller.go](../../internal/proxy/upstream/caller.go):

1. `endpoint.base_url` holds the platform URL template (for example `https://{host}/serving-endpoints`).
2. `profile.endpoint.host` fills `{host}` (or `profile.endpoint.base_url` overrides the entire URL).
3. `endpoint.wire_paths[wire]` appends the dialect prefix (`/anthropic`, `/gemini/v1beta`, or `""`), and
   `upstream.WirePath` appends the standard wire suffix (`/v1/messages`, `/chat/completions`, `/responses`,
   `/models/<id>:streamGenerateContent`).
4. `model_naming.served_template` and `version_separator` map the plain catalog model ID (`claude-sonnet-5-5`) to the
   upstream spelling (`databricks-claude-sonnet-5-5` or `claude-sonnet-5.5`).
5. Databricks AI Gateway endpoints live on the provider's `gateway_endpoint` (`https://{host}/ai-gateway`, `wire_paths`,
   `headers_drop`) and resolve through verified `GroupGateway` (`system.ai.<id>`) rows in `state/providers/reach.db`
   (`reach.MatrixInput` / `reach.Check`). Databricks routing admits only `ok` rows in `reach.db`, tries each workspace's
   service principal (`m2m`) before its paired user sign-in (`oauth`), confines multi-profile sessions to their minted
   `SessionClaims.Profiles` via `admitClaimed`, and labels them `(<n> profiles)`.

The proxy applies `endpoint.headers_add`, `endpoint.headers_drop` and `endpoint.http_version` for each hop.
See [providers.md](providers.md) for reload behavior.

### 4.2 Bidirectional Proxy Routing (`fable` <-> Databricks / Anthropic)

The loopback proxy (`127.0.0.1:18765`, [server.go](../../internal/proxy/daemon/server.go)) isolates the host session's
environment from every dispatched child so both directions work without credential, header, or env bleed:

```mermaid
flowchart LR
  subgraph DirA["Direction A: Databricks Session -> Fable"]
    S1["Host Claude Session<br/>(ANTHROPIC_BASE_URL=proxy/p/prod)"] --> W1["Group 1 Widening<br/>(claude-fable-5-2 unserved on dbx)"]
    W1 --> L1["dispatch/launch<br/>scrubs servingEnv + sets /p/ultra"]
    L1 --> P1["Loopback Proxy<br/>VerifyBinding(anthropic, ultra, host)"]
    P1 --> U1["Anthropic API (HTTP/1.1)<br/>CLAUDE_CODE_OAUTH_TOKEN + oauth beta"]
  end

  subgraph DirB["Direction B: Anthropic Session -> Databricks Dispatches"]
    S2["Host Anthropic Session<br/>(own login, ANTHROPIC_BASE_URL unset)"] --> W2["agents/*.md Thin Wrapper<br/>agents dispatch --pool databricks"]
    W2 --> L2["dispatch/launch<br/>sets /p/dev|qa|prod + cct_ token"]
    L2 --> P2["Loopback Proxy<br/>VerifyBinding(databricks, profile, host)"]
    P2 --> U2["Databricks Serving Endpoint<br/>M2M/OAuth + drop betas + FitThinking"]
  end
```

- **Direction A — Databricks session calling `claude-fable-5-2`:**
  1. The parent session runs with `ANTHROPIC_BASE_URL=http://127.0.0.1:18765/p/<dbx-profile>` and `servingEnv`
     (`ANTHROPIC_DEFAULT_*_MODEL`, `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS`).
  2. In this example the workspace does not serve `claude-fable-5-2` and the request permits native widening.
     The planner selects `anthropic·ultra`.
  3. `claudeWiring` in [env.go](../../internal/dispatch/launch/env.go) drops every `servingEnv` variable whenever
     `r.Provider != databricks` and binds the child to `http://127.0.0.1:18765/p/ultra` with a scoped `cct_` token.
  4. `upstream.Caller.Do` ([caller.go](../../internal/proxy/upstream/caller.go)) checks `token.VerifyBinding`, attaches
     `CLAUDE_CODE_OAUTH_TOKEN` and `oauth-2025-04-20`, and sends over `clientFor("1.1")` (HTTP/1.1).
- **Direction B — Anthropic session dispatching to Databricks (`dev`/`qa`/`prod`):**
  1. An in-context subagent inherits the host's Anthropic provider, so `agents/*.md` relays Databricks work through
     `claude-code agents dispatch --pool databricks`.
  2. Each leaf gets its own resolved Databricks row (`profile` spread across `dev`, `qa`, `prod`, or paired `m2m` SPs)
     and dials `http://127.0.0.1:18765/p/<profile>` (plus `/d/<dispatch>`, `/s/<slot>` on warm `opencode serve`, or
     `X-Harness-Dispatch` / `X-Harness-Agent-Type` on warm `pi`).
  3. The proxy swaps `cct_` for the profile's bound token (`reach.AccountBinding` verified against `WorkspaceHost`),
     drops rejected experimental betas (`applyHeadersDrop`), fits `ThinkingMode` / `max_output` / `schema_drop`, and
     translates across wires through `internal/proxy/msg`.

---

## 5. `pi` Runner and `opencode-pi` Two-Tier Runner Orchestration

### 5.1 `pi` Cross-Agent RPC Runner (`--runner pi`, `internal/driver/pi`)

`pi` is a persistent RPC execution runner (`pi --mode rpc`), never a vendor `AgentID`. It runs any of the five typed
external agents (`claude`, `codex`, `copilot`, `gemini`, `opencode`) over Anthropic, OpenAI, Responses, and Gemini
wires while preserving the caller's `route.AgentID` and `agent_type` on every dispatch record and usage row.

- **Verified default promotion (`runner_defaults`):** when a caller omits `--runner`, `defaultRunner` in
  [planner.go](../../internal/provider/routing/pick/planner.go) checks `table.Table.RunnerDefault`
  ([rules.go](../../internal/provider/routing/table/rules.go)). Verified `(agent, provider, family)` cells promote
  automatically onto `runner: pi` without changing the row schema.
- **Warm daemon pool (`internal/gateway/proxy_pi.go`, `internal/driver/pi/pool.go`):** the loopback proxy hosts warm
  `pi --mode rpc` workers at `/_workers/run` sized from the leaf tier (`warm_workers: 2`, `max_workers: 12`,
  `idle_ttl_seconds: 600` with timer-driven reaping back to the warm floor).
- **Session & contract guarantees (`pool_session.go`, `handback.go`, [config.go](../../internal/driver/pi/config.go)):**
  - Pooled turns continue an existing `--session` via RPC `switch_session` instead of spawning a cold process, and
    fail cleanly when an extension cancels `new_session`.
  - Maps all effort levels including `max`, auto-cancels `extension_ui_request` dialogs during both control and stream
    phases, injects per-turn `system_prompt`, and enforces typed JSON-Schema `handback` (`terminate: true`).
  - Sends `X-Harness-Dispatch`, `X-Harness-Try`, and `X-Harness-Agent-Type` headers on every pooled turn so
    [server.go](../../internal/proxy/daemon/server.go) attributes `-leaf` proxy calls back to the exact dispatch ID
    and `agent_type` (falling back from the shared pool token to `HeaderAgentType` when the ID suffix is `-leaf`).

### 5.2 `opencode-pi` Two-Tier Runner Orchestration (`route.PoolTopology`)

The `opencode-pi` topology ([topology.go](../../internal/core/route/topology.go)) composes a warm `opencode serve`
middle coordinator over a warm `pi --mode rpc` leaf swarm. Both tiers consume the same uniform route row; the topology
only supplies tier overlays, worker bounds, depth caps, and cooldowns.

```mermaid
flowchart TD
  R["Root Session (depth 0)<br/>claude / agy · plans &amp; owns root files"] --> M["Middle Tier (PoolRoleMiddle, depth 1..2)<br/>warm opencode serve · /_leases · /s/&lt;slot&gt;<br/>warm=2, max=4, ttl=900s · code_mode + fan_out"]
  M -->|"fanout.go (--runner pi --brief)<br/>or codemode --swarm / /swarm RPC"| L1["Leaf 1 (PoolRoleLeaf, depth 2..3)<br/>warm pi --mode rpc · databricks·dev<br/>X-Harness-Dispatch + Handback JSON"]
  M --> L2["Leaf 2 (PoolRoleLeaf, depth 2..3)<br/>warm pi --mode rpc · databricks·qa<br/>X-Harness-Dispatch + Handback JSON"]
  M --> L3["Leaf N (up to max_workers=12)<br/>warm pi --mode rpc · databricks·prod<br/>X-Harness-Dispatch + Handback JSON"]
  L1 --> D["state/dispatch/ (trace.parent + trace.task_key)<br/>Parent-keyed recovery on restart (reused = N)"]
  L2 --> D
  L3 --> D
  D -->|"Typed Handback + usage ledger"| M
```

| Tier (`route.PoolRole`) | Default Runner &amp; Route | Worker Bounds | Proxy Usage Attribution | Capabilities |
| --- | --- | --- | --- | --- |
| `middle` (`PoolRoleMiddle`) | `opencode`, `runner: serve`, `provider: databricks`, `model: claude-sonnet-5-5`, `tier: standard`, `effort: medium` | `warm_workers: 2`, `max_workers: 4`, `idle_ttl_seconds: 900` | Warm server `OPENCODE_CONFIG_CONTENT` injects `/s/<slot>` (`internal/driver/opencode/upkeep.go`); `daemon.Server.leaseForSlot` tags `dispatch`, `try`, `agent: opencode` | `code_mode`, `fan_out` |
| `leaf` (`PoolRoleLeaf`) | `agent_type: claude`, `runner: pi`, `pool: databricks`, `tier: fast`, `effort: low`, `spread_profiles: true` | `warm_workers: 2`, `max_workers: 12`, `idle_ttl_seconds: 600` | Pooled Pi turn headers (`X-Harness-Dispatch`, `X-Harness-Try`, `X-Harness-Agent-Type`) attribute `-leaf` rows to `agent: claude` and the leaf ID | `code_mode` |

- **Two fan-out surfaces over one leaf pool:**
  - Multi-brief CLI fan-out: `claude-code agents dispatch --runner pi --brief ...`
    ([fanout.go](../../internal/agents/fanout.go)) spreads leaves across logins (`routing/slots`), retries failed
    leaves once after `cooldown_ms` (`2000ms`), and attaches each leaf's `handback` to the consolidated report.
  - Batch codemode swarm: `claude-code agents codemode --swarm @tasks.json` / `--swarm-status <parent-id>`
    ([swarm.go](../../internal/agents/swarm.go), `/swarm` RPC in [rpc.go](../../internal/dispatch/codemode/rpc.go))
    fans out up to `EffectiveMaxWorkers(12)` warm Pi leaves and keys completed records in `state/dispatch/` by
    `(trace.parent, trace.task_key)` so a restarted middle coordinator reuses finished leaves (`reused = N`) with zero
    duplicate spawns.
- **Tier choice (`--runner pi`):** `ChooseSubtree` and `subtreeRole` ([subtree.go](../../internal/agents/subtree.go))
  pick the tier from the trace. At a sub-tree root a single brief with `--model` runs as a Pi leaf on that model; with
  no model, or with `--mode fan-out`, a tools-on, single-brief dispatch runs as the opencode middle (level 1). Under a
  middle it runs as a pi worker (level 2, `worker: true`). Both levels keep the requested roster label in `agent_type`
  while `route.agent` and `route.runner` describe the executing hop. For example, `--agent gemini` shows `gemini` on
  both paths and `--agent opencode` shows `opencode` on both. OpenCode and Copilot each support multiple model
  families. OpenCode also coordinates the RPC worker pool. The coordinator uses its own roster contract even when the
  visible label belongs to another agent. A worker's own `--runner pi` opens a new sub-tree. Multi-brief fan-out takes
  the leaf tier's caps. A task that names no runner, provider or
  profile and would plan on pi takes the same tier choice (`defaultsToPi`). `plan run` orders default to `runner: pi`
  and take the middle at a root (`planOrderRoute` in `internal/cli/order_run.go`), each with a 30m default deadline
  (`runScheduledOrder`). When the middle cannot run (opencode not installed, or its route has no hop) a dispatch and an
  order both fall back to pi directly, then to the route as asked, with a `notice only` line. The
  middle's prompt (`coordinatorPrompt`) names the caller's `--agent`, route flags and `--parent <middle id>`, gives
  each worker half the middle's remaining time (`workerTimeout`), restarts a timed-out worker once, then splits or
  reports it unfixed.
- **Nesting bounds (trace, not environment):** a child process gets only `CLAUDE_CODE_DISPATCH_ID`
  (`ChildEnv`); `Nest` reads the parent's record and derives the child with `subagents.Trace.Child` (depth + 1,
  level + 1, same `root`). `PoolTopology.EffectiveMaxDepth()` (`max_depth`, default `6`) caps trace depth and
  `EffectiveMaxLevels()` (`max_levels`, default `2`) caps the level inside one sub-tree. `CapDepth` marks `fan_out`
  `applied: false` past either, and the worker executes strictly as a terminal leaf.
- **Tier abilities:** `workflow.ParseTierAbilities` reads tier capabilities. `TierAbilities.AbilityPlans` applies
  `fan_out` on any runner, but `code_mode` needs Pi.
- **Folded-tree gate:** [treeGate](../../internal/agents/gate.go) checks the collector repository. The presence of
  `internal/assets/layers.toml` selects `make format WHAT=go,docs`; independently, `go.mod` selects `go vet ./...`
  and `go build ./...`. With neither marker it supplies no commands. This is not the workflow `lane.gate` stage.

---

## 6. Typed External Agents (`agents/*.md`) and Model Labels

Every external agent carries a stable roster label (`route.AgentID`) in dispatches, traces, and usage rows — even when
the execution runner is `pi`.

| Agent ID & File | Role & Default Wrapper Model | Discovery Group | Self-Relay Guard (`$CLAUDE_CODE_DISPATCH_ID`) | Routed Launch Wiring ([env.go](../../internal/dispatch/launch/env.go)) | Driver Package |
| --- | --- | --- | --- | --- | --- |
| `claude` ([claude.md](../../agents/claude.md)) | General-purpose terminal worker (`model: sonnet`, `disallowedTools: [Agent]`); relays only cross-provider/flag asks | Group 1 (family-locked, widens native) | Ends with `-claude` | `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `--model`, Databricks `ANTHROPIC_DEFAULT_*_MODEL` | `internal/driver/claude` |
| `codex` ([codex.md](../../agents/codex.md)) | Cross-family review, second-pass debugging, coding (`tools: [Bash]`, `model: haiku` wrapper) | Group 1 (family-locked, widens native) | Host is `codex` or ends with `-codex` | `OPENAI_API_KEY`, `-c model_provider=claude-code`, `base_url`, `wire_api="responses"`, `-m <model>` | `internal/driver/codex` |
| `copilot` ([copilot.md](../../agents/copilot.md)) | Delegated edits, mechanical fixes, worktree lanes (`tools: [Bash]`, `model: haiku` wrapper) | Group 2 (open catalog) | Host is `copilot` or ends with `-copilot` | `COPILOT_PROVIDER_BASE_URL`, `COPILOT_PROVIDER_TYPE`, `COPILOT_PROVIDER_WIRE_API`, `COPILOT_MODEL`, `COPILOT_PROVIDER_BEARER_TOKEN` | `internal/driver/copilot` |
| `gemini` ([gemini.md](../../agents/gemini.md)) | Research arm, codebase scouting, external docs, science plugins (`tools: [Bash]`, `model: haiku` wrapper) | Group 1 (family-locked, widens native) | Host is `gemini`/`agy` or ends with `-gemini` | `AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_WIRE_PROTOCOL`, `AGY_LLM_GATEWAY_MODELS`, `AGY_LLM_GATEWAY_API_KEY`, `--model` | `internal/driver/gemini` |
| `opencode` ([opencode.md](../../agents/opencode.md)) | Middle coordinator, coding, docs, worktree lanes (`tools: [Bash]`, `model: haiku` wrapper) | Group 2 (open catalog) | Host is `opencode` or ends with `-opencode` | `OPENCODE_CONFIG_CONTENT` (`@opencode/ai/providers/*`), `CLAUDE_CODE_DISPATCH_TOKEN`, `--standalone`, `OPENCODE_CLI_CONFIG_CONTENT` | `internal/driver/opencode` |
| `pi` (runner only) | Warm RPC pool runner (`--runner pi`); never an `AgentID` | Group 2 (open catalog) | Reports caller's `route.AgentID` | Private `models.json` (`providers.run`), `$KEY_ENV`, `X-Harness-Dispatch`, `X-Harness-Try`, `X-Harness-Agent-Type` | `internal/driver/pi` |

**Forwarding contract for Codex, Copilot, Gemini and OpenCode:** `tools: [Bash]` and `model: haiku` govern
only the forwarding hop. The dispatched worker uses the resolved route and the caller's tool settings.
Wrappers strip and forward only explicitly requested route flags (`--workdir`, `--model`, `--tier`, `--effort`,
`--pool`, `--fallback`, `--provider`, `--profile`, `--runner`, `--role`, `--session`, `--ability`, `--timeout`,
`--tools`, `--format`, `--direct`) and never silently fall back to the host session when a dispatch fails.

---

## 7. Connections to Go Code (`codegraph` Layer Map)

Dependencies flow strictly downward from rank `13` to rank `0` ([layers.toml](../../internal/assets/layers.toml)). Each
schema layer maps to its owning Go package and types:

| Rank & Layer | Package & Key Files | Primary Go Types / Functions | Schema Responsibility |
| --- | --- | --- | --- |
| `0 platform` | `internal/platform/jev`, `internal/platform/parallel` | `jev.Client`, `jev.LoadRegistry`, `parallel.Map` | TypeSafe System One primitives; bounded concurrent Go fan-out |
| `1 core` | [overlay.go](../../internal/core/route/overlay.go), [resolved.go](../../internal/core/route/resolved.go), [topology.go](../../internal/core/route/topology.go), `internal/core/route/route_enums.go` | `route.Overlay`, `route.Resolved`, `route.Pool`, `route.PoolTopology`, `TierPoolSpec`, `PoolRole`, `ThinkingMode` | Shared request selector, pool enums, resolved coordinates, and two-tier pool topology with zero I/O |
| `1 core` | [binding.go](../../internal/core/reach/binding.go), `internal/core/reach/inventory.go` | `reach.AccountBinding`, `reach.Inventory`, `reach.ReachEntry`, `reach.ServedModel`, `reach.AuthKind` | Closed availability inventory and atomic credential-to-host binding |
| `1 core` | [driver.go](../../internal/core/subagents/driver.go), [run.go](../../internal/core/subagents/run.go) | `subagents.LaunchSpec`, `subagents.Driver`, `subagents.SessionHandle`, `subagents.Trace`, `subagents.Run` | Traveling launch payload, normalized stream messages, and parent/depth/task_key trace |
| `0 platform` | [providers/defaults.json](../../internal/assets/providers/defaults.json), [models/defaults.json](../../internal/assets/models/defaults.json), [routing/defaults.json](../../internal/assets/routing/defaults.json), [decisions/defaults.json](../../internal/assets/decisions/defaults.json) | Embedded JSON assets (`internal/assets/embed.go`) | Shipped provider, routing, `runner_defaults`, `agent_pools`, model catalog, and Jev contracts |
| `2 store` | `internal/store/vault`, `internal/store/statefile` | `vault.Store` (`state/vault-v1.db`), `statefile.Registry` | Sealed secrets, env entries, live JSON overlays, and schema versioning |
| `4 provider` | [model.go](../../internal/provider/registry/model.go), [endpoint.go](../../internal/provider/registry/endpoint.go), [rules.go](../../internal/provider/routing/table/rules.go), [planner.go](../../internal/provider/routing/pick/planner.go) | `registry.ProviderSpec`, `registry.ProfileSpec`, `registry.Endpoint`, `table.Table`, `pick.Plan` | Merge defaults + vault overlays, resolve endpoint templates, apply `runner_defaults`, build `RoutePlan` |
| `5 proxy` | [server.go](../../internal/proxy/daemon/server.go), [caller.go](../../internal/proxy/upstream/caller.go), `internal/proxy/ladder`, `internal/proxy/msg` | `daemon.Server`, `leaseForSlot`, `upstream.Caller.Do`, `ladder.Walker`, neutral `msg` wire codecs | Loopback `/p/<profile>/d/<dispatch>/s/<slot>` routing, `VerifyBinding`, beta/thinking/schema fitting, wire translation |
| `7 driver` | `internal/driver/{claude,codex,copilot,gemini,opencode,pi}` ([config.go](../../internal/driver/pi/config.go), `internal/driver/pi/pool.go`, `internal/driver/opencode/upkeep.go`, [driver.go](../../internal/driver/copilot/driver.go)) | Per-agent `subagents.Driver` adapters, `pi.Pool`, `opencode.Pool`, `withSlotBaseURL` | Project `LaunchSpec` onto vendor CLI/RPC configs, host warm Pi/OpenCode pools, emit trace headers & `/s/<slot>` |
| `8 workflow` | [engine.go](../../internal/workflow/engine.go), [launch_input.go](../../internal/workflow/launch_input.go), [roles.go](../../internal/workflow/roles.go) | `workflow.Engine`, `workflow.ParseTierAbilities`, `workflow.BoundedExecutor` | Noodle stage overrides + worktree pipelines; `Goroutines`/`ConcurrentAgent`/`Parallel`/`DAG`/`Loop` + clone isolation |
| `9 dispatch` | [env.go](../../internal/dispatch/launch/env.go), `internal/dispatch/exec`, `internal/dispatch/lane` | `launch.routeWiring`, `launch.claudeWiring`, `launch.AgentEndpoint` | Scrub inherited host vars (`servingEnv`), bind proxy endpoint + `cct_` token, enforce env isolation |
| `12 cli` | `internal/gateway/gateway.go`, `internal/gateway/proxy_leases.go`, `internal/gateway/proxy_pi.go` | `gateway.LoadPickInput`, `ResolvePoolTopology`, `appendAgentCells`, `mintDaemonPoolToken` | Assemble closed inventory cells and wire daemon `opencode` + `pi` warm pools with agent-scoped tokens |
| `12 cli` | [fanout.go](../../internal/agents/fanout.go), [swarm.go](../../internal/agents/swarm.go), [codemode.go](../../internal/agents/codemode.go) | `runMultiBriefDispatch`, `RunSwarm`, `ListSwarmChildren`, `/swarm` RPC | Multi-brief `--runner pi` fan-out and parent-keyed `codemode --swarm` recovery over `state/dispatch/` |

---

## 8. Checking a change

`claude-code doctor model-windows` reports catalog IDs with a zero context window without calling a model.
`claude-code doctor smoke` uses real models in temporary repositories to exercise fan-out, reviewer edits,
compaction, middle and worker dispatch, background recovery and live steering. It is opt-in.
