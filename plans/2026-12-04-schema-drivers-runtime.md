# Plan: Agent drivers, execution runtime, live sessions and extensions

Suggested slug: schema-drivers-runtime

Date: 2026-12-04. Snapshot: `/Users/edotau/.claude` codegraph audit.

Status: draft. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): empty directory, no Go code
ported, no tests until a feature is finished. Citations to `internal/...` refer to `/Users/edotau/.claude` for
behaviour reference only.

## Context

**Why this plan exists (codegraph + reliability evidence).** Roughly **75,000 non-test Go LOC** (nearly a quarter of
the old repository) sits in the driver and dispatch execution layer and had no dedicated catalog:

| Old package cluster | Files | Non-test LOC | Fan-in | Key defect today |
| --- | --- | --- | --- | --- |
| `internal/driver/{claude,codex,copilot,copilot/sdk,copilotauth,gemini,opencode,pi}` | 63 | 22,447 | 4–7 each | Fat 25-method `Driver` interface (`engine.go:26-107`) + blank-import registration; `driver/opencode <-> proxy/server` is the #2 co-change pair (weight 19) |
| `internal/agent` | 63 | 27,018 | 34 | Monolithic god-package mixing routing, env build, live sockets, budget, record I/O, takeover, remote SSH |
| `internal/agent/{ask,inspect,tree,tools,msg,retry,wire}` | 75 | 25,600 | 1–26 | Relay-wait returns before child finishes; gemini 20% and opencode 25% success rate; 51/137 opencode stalls dropped 4k–11k output tokens |
| `mods/{agents-band,agents-chat,codemode,dispatch-spawn,slash-usage}` | 24 | TS/TSX | — | Uncatalogued extension contract between Go harness and TypeScript agent plugins |

**Rulings that bind this design:**
- Vocabulary: agents are `claude`, `codex`, `copilot`, `gemini`, `opencode`; `pi` is a `Runner`, never an agent;
  `coworker` is retired; `codex app-server` is not pursued.
- `opencode serve` is a first-class programmable agent server — reliability is fixed in the server path, never routed
  around.
- Ranked idea #1 from [2026-12-04-survey-go-projects.md](2026-12-04-survey-go-projects.md): one compact `Driver`
  interface (hotplex shape) with optional capability interfaces found by type assertion, registered explicitly (no
  blank imports).

## 1. Layering and package split

| Layer (rank) | Package | Owns | May NOT import |
| --- | --- | --- | --- |
| `core` (1) | `core/driver` | `Driver` interface, optional interfaces (`LiveDriver`, `ServerPool`, `InteractiveDriver`, `HandbackAdapter`), `LaunchSpec`, `StreamChunk` | anything above rank 1 |
| `driver` (7) | `driver/registry` | explicit constructor map `NewRegistry(deps)` (replaces blank imports) | `run`, `flow`, `cli` |
| `driver` (7) | `driver/{claude,codex,copilot,gemini,opencode,pi}` | one isolated directory per vendor/runner (`within = "isolated"`): argv/env builder, stream parser, auth presence probe, vendor quirk handling | sibling drivers, `run`, `flow` |
| `run` (8) | `run/exec` | single-dispatch supervisor: hop walker, stall/idle/deadline watchdogs, partial-output salvage, relay-wait tracker, takeover | `flow`, `hooks`, `cli` |
| `run` (8) | `run/live` | held-session unix socket server (`<state>/dispatch/<id>.sock`, 0600 + peer-uid, max 4 live slots, mid-run steering) | `flow`, `cli` |
| `run` (8) | `run/contract` | contract lifecycle (`opened -> working -> verified -> closed | failed`), terms, sub-contract caps | `flow`, `cli` |
| `run` (8) | `run/tree` | dispatch record reader, parent/child tree view, orphan reaper (`lost` transitions), chat/msg MCP server | `flow`, `cli` |

**Fixing the `proxy` ↔ `driver/opencode` inversion:** `driver/opencode` (rank 7) owns the warm `opencode serve` pool
and session lease manager. `proxy` (rank 5) never imports `driver/opencode`; if the standing proxy daemon exposes
`/internal/opencode/*`, it delegates through a narrow `core/servers.LeaseManager` interface injected at startup from
`ops`/`cli` (rank 11–12), or the pool runs as its own lightweight local server.

## 2. The unified `Driver` interface (`core/driver`)

Replaces the 4-interface, 25-method `agent.Driver` (`engine.go:26-107`). Route selection moved to `provider/routing`
(`pick.Plan`), and config rendering moved to `tool/vendorcfg` (`Codec`), leaving drivers focused strictly on
execution:

```go
// Driver runs one resolved route for one agent or runner.
type Driver interface {
    Name() route.AgentID                      // or runner name for pi
    Runners() []route.Runner                  // supported runners: cli, serve, pi, sdk, http
    Available(ctx context.Context) error      // binary/runtime presence check
    Prepare(ctx context.Context, req LaunchRequest) (LaunchSpec, error)
    Run(ctx context.Context, spec LaunchSpec, sink event.Sink) (RunResult, error)
    Abilities() []AbilityRow                  // vendor features this driver can turn on (section 6); may be empty
}

// Optional abilities discovered by type assertion (never fat methods on Driver):
type LiveDriver interface {
    StartLive(ctx context.Context, spec LaunchSpec) (LiveHandle, error)
    // LiveHandle: SendTurn(prompt), Steer(text), StopTurn(), Close(), Events() <-chan event.StreamEvent
}
type InteractiveDriver interface {
    Interactive(ctx context.Context, req LaunchRequest) (ExecPlan, error)
}
type HandbackDriver interface {
    SupportsTypedHandback() bool              // true for pi RPC and verified opencode plugin
}
```

**Prompt transport rule (`survey-go-projects.md`, claude-code-go pattern):** any prompt exceeding 100 KiB switches
automatically from argv to stdin (`LaunchSpec.Stdin`) across every CLI driver to avoid `E2BIG` failures.

## 3. Per-driver contracts and reliability fixes

| Driver | Runners | Stream format | Hand-back | Known reliability defects fixed in rebuild |
| --- | --- | --- | --- | --- |
| `claude` | `cli` | `-p --output-format stream-json` | trailing JSON / `UNFIXED:` | keep raw JSON alongside typed `event.StreamEvent`; write `plansDirectory` from `platform/paths.ResolvePlans` |
| `codex` | `cli` | `exec --json` | trailing JSON | never pursue `codex app-server`; pass config overrides via `-c key=value` for headless runs |
| `copilot` | `sdk`, `cli` | `github/copilot-sdk/go` RPC | trailing JSON | isolate SDK dependency strictly inside `driver/copilot` so `.hookd` and `.rtkwrap` never link it; map `SessionLimitsExhausted` to `meter.LimitHit{kind: cost, unit: credits_nano}` |
| `gemini` | `cli` | `agy` headless stream-json | trailing JSON | **20% success today:** add explicit first-event readiness probe, capture `thinking_tokens` as reasoning progress (preventing false stall kills), preserve partial text on cutoff, surface auth vs quota errors distinctly via `ReachError` |
| `opencode` | `serve`, `cli` | `opencode serve` REST + `/api/event` SSE + `opencode run --format json` | plugin `handback` tool (fallback: trailing JSON) | **25% success today (51/137 stalls):** (1) record `runner: serve` explicitly; (2) support tool-less sessions on leased servers (`permissions: off`) for reviews; (3) emit `reasoning` parts as progress events so thinking does not trigger 2m0s stall cutoffs AND keep partial text+reasoning on cutoff; (4) two-strike `/api/info` health check, one slot spawning at a time, session-scoped env isolation, explicit version probe (no V1 fallback on unknown version); (5) detect dropped SSE event stream and reconnect/reconcile session state |
| `pi` | `pi` | `--mode json` (one-shot), `--mode rpc` (live/workflow) | typed `handback` & `gate` RPC tools | wait on proxy `/healthz` before launch (fixes 3s startup fallback); attach `.rtkwrap` PATH shim; keep `--no-mcp --no-skills --no-extensions` |

Plus the driver-less **`http` runner** (`run/exec/http.go`): streams directly via `proxy/dialect` for tool-less
one-shot tasks, always routed through the loopback proxy (or recording a `UsageRow` directly) so spend caps and
usage accounting are never bypassed.

## 4. Execution supervision (`run/exec` and `run/live`)

### 4.1 Watchdogs and partial-output salvage

Every dispatch runs under three independent timers derived from `meter.Limit`:

1. **First-output stall (`Budget: stall`):** reset by ANY model progress event (`text`, `thinking`/`reasoning`,
   `tool_use`, proxy token-ledger growth via `ledger.Follower`). Prevents false stalls during long thinking phases.
2. **Post-output idle (`Budget: idle`, default 15 m):** reset by output, tool calls, or ledger activity.
3. **Wall deadline (`Budget: deadline`, default 45 m / 90 m frontier):** hard bound.

**Salvage invariant:** on any cutoff (`stall`, `idle`, `deadline`, `canceled`), `run/exec` flushes all buffered text
and reasoning deltas to `events.jsonl`, sets `Dispatch.partial = true`, populates `stopped_at {event, tool_calls,
text_bytes}` and `changed` (via `git status --porcelain`), and writes the terminal record before terminating the
process group.

### 4.2 Relay-wait and takeover contract

Directly addresses the memory-bank defect *"relays hand back before the job ends"*:

- A sub-orchestrator / relay dispatch registers its children via `Trace.parent`.
- When a relay process exits, `run/exec` scans `Trace.parent == relay.ID`:
  - If any child dispatch is still `running`, `Completion.children_running` lists them; `agents wait` / the parent
    workflow awaits those children or triggers `takeover` rather than marking the parent stage `passed`.
- **Takeover (`Dispatch.takeover_of`):** if a carried child hits a recoverable cutoff (`stall`/`idle`/`deadline`) with
  partial work on disk, a successor dispatch inherits its lane, reads its `stopped_at` and `changed` files, and sets
  `Trace.takeover_of`.

### 4.3 Live held sessions (`run/live`)

- Supported by drivers implementing `LiveDriver` (`claude`, `gemini`, `pi`, and leased `opencode` sessions).
- Unix domain socket `<state>/dispatch/<DispatchID>.sock` (mode `0600`, verified with `platform/proc.PeerUID`).
- Bounded by `maxLiveSessions = 4` (configurable; each idle node process holds ~200–400 MB RSS) and `defaultLiveIdle
  = 10m`.
- Protocol: NDJSON `LiveRequest{schema, prompt, steer}` in, `event.StreamEvent` lines out. If a turn is in flight and
  `steer: false`, returns `busy` and stores the message in the chat log so no user input is lost.

### 4.4 Orphan reaper (`run/tree`)

- Any reader (`agents tree`, `agents status`, `run resume`) runs a non-blocking liveness sweep over `status: running`
  records using `platform/proc.Alive(pid, pid_start)`.
- Dead processes with no terminal status transition to `DispatchStatus: lost` (and release their `slots.Slot` and
  `Claim`s). If the owning run is also dead, the step receives a `lost` completion transition so runs never hang.

## 5. TypeScript extensions (`mods/`) contract

Today five TypeScript plugins live under `mods/`:

| Mod | Purpose | Harness contract |
| --- | --- | --- |
| `agents-band` | Live subagent status band in editor/CLI UI | reads `agents tree --format json`; opt-in (not force-loaded at launch) |
| `agents-chat` | In-editor agent messaging panel | calls `agents msg` JSON surface |
| `codemode` | Code-mode toggle and script execution UI | reads/writes `shellwrap.CodeModeFlag` |
| `dispatch-spawn` | Spawns and tracks background dispatches from host UI | calls `agents dispatch --format stream-json` |
| `slash-usage` | `/usage` slash command display | reads `usage --format json` |

**Contract rule:** `mods/` communicate with Go exclusively through versioned CLI JSON outputs (`schema` field on every
envelope/tree/usage document) — never by reading internal `state/` files directly. `layers.toml` ignores `mods/**`
for Go checks; `codegraph` indexes `mods/` under `Lang: typescript`.

## 6. Abilities: one entry point for vendor features (fan-out, code mode)

Owner, 2026-12-04: every vendor has its own swarm or fleet feature and its own code mode; "the shared entry point I
wanted [is a] function of some sort that when called can map to any of the vendor with that feature so in the event
we need to call it from any agent it could deterministically map to the correct call, same with code-mode."
Ruling the same day: the default is the harness's own implementation, with a parameter to call another.

**Today (reference only).** The old harness holds this in two unrelated tables: a per-driver support table whose
fields are `Native`, `Emulated` or `None` (`Caps`, where `Fleet` is `Native` for copilot alone), and a separate
per-agent code-mode row (`agentid.RouteFacts.CodeMode`). "Fleet" is a flag that reaches only Copilot; code mode is
three unrelated switches.

### 6.1 Types (`core/driver`, rank 1)

| Type | Values or fields | Meaning |
| --- | --- | --- |
| `Ability` | `fan_out` · `code_mode` · `code_only` | One agent runs several workers at once · the agent writes scripts that call its tools · script-only: every tool goes through scripts |
| `Via` | `harness` (default) · `native` · an `AgentID` | Whose implementation runs: the harness's own · the dispatch's own agent · that named agent's native feature |
| `Switch` | `kind` (`env`, `settings_env`, `config_key`, `rpc`, `tool`, `extension`), `name`, `value` | How a native ability is turned on for one launch |
| `AbilityRow` | `ability Ability`, `switch Switch`, `direct_only bool`, `runners []route.Runner`, `verified bool` | One native ability of one driver; `direct_only` = not on a gateway or cloud-provider route; `verified` = a live check has passed in this tree |
| `AbilityPlan` | `ability`, `asked Via`, `used Via`, `agent AgentID`, `switch *Switch`, `applied bool`, `reason string` | What `Bind` decided for one dispatch; stored on the dispatch record as `abilities []AbilityPlan` |

### 6.2 The function (`driver/registry`, rank 7)

`Bind(ability Ability, via Via, r route.Resolved) AbilityPlan` — pure, table-driven, no I/O.

| `via` | Result |
| --- | --- |
| `harness` (or absent) | The harness implementation below. `used: harness` |
| `native` | The row of `r.Agent` for this ability; its `switch` is applied to the launch. `used: native` |
| an `AgentID` | That agent's row; the dispatch is routed to that agent (its own pin and route), and its `switch` is applied |
| any, when no row or no harness implementation fits the route | `applied: false` with `reason` naming who can (`"copilot has native fan_out; harness fan_out needs a fan_out stage"`). The dispatch still runs, without the ability, and its record carries the reason. Nothing is substituted and nothing is refused (R40); this is what the old code-mode path does today |

Harness implementations:

| Ability | Harness implementation | Needs |
| --- | --- | --- |
| `fan_out` | The workflow schema's `kind: fan_out` step: the harness dispatches each worker itself, so every worker has its own record, tier, route and budget, on any vendor | nothing |
| `code_mode`, `code_only` | The harness's code-mode extension from `mods/codemode`, loaded into the runner | `runner: pi` |

### 6.3 Native rows (from the old drivers at `adda8132b`; not from vendor documentation)

| Agent | `fan_out` | `code_mode` |
| --- | --- | --- |
| `claude` | `tool`: the vendor's subagent tool allowed for the run. The old harness never turned it on for a dispatched leaf; `verified: false` | `settings_env` `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=on`, `direct_only` |
| `codex` | `config_key` under `features.multi_agent_v2`. The old harness sets `disable_native_tools`; the enabling keys were not read; `verified: false` | none |
| `copilot` | `rpc`: the SDK's fleet start call (`runner: sdk`) | none |
| `gemini` | none recorded | none |
| `opencode` | `tool`: its `task` subagent tool. No old table entry; `verified: false` | `env` `OPENCODE_EXPERIMENTAL_CODE_MODE=on` |
| `pi` | none (it runs with extensions off) | none natively; it is the runner of the harness implementation, which also has `code_only` |

A row with `verified: false` is listed so the table is complete; `Bind` uses it only after its live check passes.

### 6.4 Where it is called from

| Caller | Form |
| --- | --- |
| A person or any agent's shell | `claude-code agents dispatch --ability fan_out[=<via>] --ability code_mode[=<via>] -- <task>`; `=<via>` omitted means `harness` |
| A workflow step | `abilities: {fan_out: copilot, code_mode: harness}` in the typed stage block; a `kind: fan_out` step is `fan_out: harness` unless it says otherwise |
| Any agent through MCP | the harness MCP server's dispatch tool takes the same `abilities` map |
| Lookup | `claude-code agents abilities [--format json]` prints every agent's rows and the harness implementations |

`--dry-run` prints each `AbilityPlan` before anything runs. The old `--fleet` flag and the `codemode` overlay key
are not carried: `--ability fan_out=copilot` and `--ability code_mode` (or `code_only`) replace them.

**Why the default is the harness.** A native fan-out runs its workers inside one vendor, on that vendor's models,
and the harness sees one dispatch: no per-worker record, tier, budget or other-family reviewer. The harness
implementation keeps all four. Native is one argument away when the vendor's own feature is wanted.

### 6.5 Live checks

- `agents abilities --format json` lists six agents and three abilities, with `verified` per row.
- `agents dispatch --dry-run --ability fan_out -- <task>` prints `used: harness`; with `=copilot` it prints the
  copilot `rpc` switch and a route on copilot.
- `agents dispatch --dry-run --agent claude --provider databricks --ability code_mode=native` prints
  `applied: false` and the `direct_only` reason.
- One real run each of `fan_out=copilot` and harness `fan_out`, and of `code_mode` on `pi`; each `verified: false`
  row gets its own run before it is marked verified.

## 7. Open decisions

- [x] **D4 — Default implementation of an ability.** **Settled (owner, 2026-12-04):** the harness's own; a
  parameter (`via`) selects the dispatch agent's native feature or another agent's.
- [ ] **D1 — Where the warm `opencode serve` pool process runs.**
  (a) Injected into the standing `gateway proxy` daemon via `core/servers.LeaseManager` (one daemon process, clean
  downward dependency via interface). (b) Separate on-demand daemon `opencode-pool`. Recommended: (a) — keeps one
  daemon to supervise while preserving strict `proxy` (rank 5) vs `driver/opencode` (rank 7) isolation. Answer: —
- [ ] **D2 — `http` runner ledger path.**
  (a) Always routes through the loopback proxy so spend caps, holds and `UsageRow` logging run once in one place.
  (b) Calls upstream directly and writes `UsageRow` itself (today's `OneShotHTTP`, which bypasses proxy quota/caps).
  Recommended: (a) — removes the accounting blind spot. Answer: —
- [ ] **D3 — Live session slot cap (4).**
  Keep today's default of 4 concurrent live sessions (`maxLiveSessions = 4`), overridable by env without adding any
  new restriction. Answer: —
