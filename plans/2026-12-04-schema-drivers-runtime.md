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

## 6. Open decisions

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
