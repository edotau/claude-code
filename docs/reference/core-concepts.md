# Core Concepts

High-level map of the building blocks in `claude-code` and how they compose across the 14-layer architecture
([layers.md](layers.md)). For machine setup and config paths, see [setup.md](setup.md); for System One and Jev
decision architecture, see [system-one.md](system-one.md); for upstream project credits and adapted vocabulary/schema
mappings, see [lineage-and-vocabulary.md](lineage-and-vocabulary.md).

## Components at a Glance

| Building block | Primary packages | Responsibility |
| --- | --- | --- |
| **Agents & Runners** | `internal/driver/*`, `internal/dispatch/*`, `agents/*.md` | Execute headless or interactive sessions behind one `subagents.Driver` interface |
| **Routing & Proxy** | `internal/provider/*`, `internal/proxy/*` | Resolve `(agent, provider, profile, model, runner)` routes and bind credentials atomically |
| **Tools & Registry** | `internal/core/capability`, `internal/tools/toolset`, `internal/tools/*/tool.go` | Uniform `FunctionTool` contract, lazy init/MCP mounting, timeouts, caching, retry, structured errors |
| **Workflows & Loops** | `internal/workflow`, `internal/tools/skilldoc` | Declarative `SKILL.md` DAGs, fan-out, coalescing streaming, early exit, and convergent loops |
| **Memory Bank** | `internal/core/memo`, `internal/bank`, `internal/tools/codegraph`, `internal/dbsqlx` | Shared SQLite + Markdown bank (`memory/`), per-repo `codegraph/<repo>.md` maps, 1-hop graph recall, COW `WorkingMemory`, and pluggable backends |
| **Vault & Masking** | `internal/store/vault`, `internal/hooks/mask` | Encrypted credential/env/overlay store (`state/vault-v1.db`) and output redaction |
| **Remote & Devices** | `internal/tools/remote`, `internal/ops/devices/*` | Tailnet SSH execution and paired-device status/RPC (`agents ... --peer <name>`) |

## Agents, Runners & Routing

- **Agent vs runner:** an `agent` is one of the five vendor CLIs (`claude`, `codex`, `copilot`, `gemini`, `opencode`).
  `pi` is a runner (`--runner pi`), never an agent.
- **Thin wrappers (`agents/*.md`):** cross-agent subagent files (`codex.md`, `copilot.md`, `gemini.md`, `opencode.md`)
  stay `tools: [Bash]` forwarding wrappers over `claude-code agents dispatch` with an explicit self-relay guard checking
  the host CLI and `$CLAUDE_CODE_DISPATCH_ID`.
- **Pools (`--pool`):** `auto` (all ready slots in tier), `native` (`anthropic`/`openai`/`google`), `hybrid`
  (`opencode`/`copilot`), `databricks` (`databricks` provider), and `claude` (Claude family on Anthropic/Databricks).
- **Two-group discovery:** Group 1 (`claude`, `codex`, `gemini`) validates its own family on Databricks and widens
  unserved native models back to its native provider; Group 2 (`opencode`, `copilot`, `pi`) discovers all validated
  `READY` chat endpoints and spreads preferred profiles across distinct Databricks workspace hosts (`dev`, `prod`, `qa`).
- **Account binding:** every Databricks token carries an atomic `reach.AccountBinding`
  (`{provider, profile, host_url, auth}`) verified by the proxy before upstream calls so profiles never cross.

## Tools & Registry

Every agent-callable tool implements `capability.FunctionTool` ([tool.go](../../internal/core/capability/tool.go)):

```go
type FunctionTool interface {
    Name() string
    Spec() ToolSpec
    Call(ctx context.Context, args map[string]any) (map[string]any, error)
}
```

- **Optional schemas:** tools may also implement `capability.SchemaProvider` (`InputSchema() map[string]any`), keeping
  `capability.ToolSpec` comparable.
- **1-file adapter layout:** small and medium tool packages expose their callable surface in one `tool.go` file
  ([web/tool.go](../../internal/tools/web/tool.go), [browser/tool.go](../../internal/tools/browser/tool.go),
  [analyze/tool.go](../../internal/tools/analyze/tool.go), [bank/tool.go](../../internal/bank/tool.go)). Heavy domain
  engines such as `internal/tools/codegraph` keep their own multi-file package so slim binaries
  (`.hookd <= 27 MiB`, `.rtkwrap < 5 ms`) never pull unrelated code.
- **Thread-safe registry:** `toolset.NewRegistry` ([registry.go](../../internal/tools/toolset/registry.go)) implements
  `capability.ToolInvoker` with functional options:
  - `toolset.WithTimeout(d)` — per-call deadline cap (shared CLI default: `30s`).
  - `toolset.WithMaxConcurrentTools(n)` / `toolset.WithConcurrencyLimit(n)` — context-aware concurrency cap (`8`).
  - `toolset.WithToolCaching(ttl, maxEntries)` — bounded TTL cache for `Idempotent && Cacheable` tools (`5m`, `128`).
  - `toolset.WithMiddleware(mw...)` — composable outside-in wrappers (`toolset.WithRetry(maxAttempts, baseDelay)`).
  - `RegisterLazy(spec, loader)` — per-entry single-flight lazy init until first `Get`/`CallTool`, keeping `List()` and
    `Names()` fast.
  - `toolset.NewFuncTool[In, Out](spec, fn)` — generic adapter wrapping any typed Go function as a `FunctionTool`.
- **Lazy MCP mounting:** `mountWorkflowMCPTools` connects MCP servers only when a workflow declares `uses: [mcp:<name>]`.

## Custom Handlers & Builtin Wiring

- **Handler signature:** `capability.HandlerFunc`
  (`func(ctx context.Context, input string, caps *HandlerCapabilities) (string, error)`) receives structured
  capabilities (`caps.LLM`, `caps.Tools`, `caps.Memory`, `caps.WorkingMemory()`, `caps.SessionID`) and registers into
  the in-process `Engine.Builtins` slot via `workflow.RegisterHandler`.
- **Workflow builtins & lookup order:** builtin stages resolve Go handlers in `Engine.Builtins` first (bound via
  `workflow.RegisterTyped[In, Out]` or `workflow.RegisterHandler`), then fall back to `Engine.Tools` (`*toolset.Registry`).
  `workflow.RegisterTool(reg, tool)` copies a `capability.FunctionTool` into `Builtins`, shadowing any matching toolset
  entry. List both sources with `claude-code workflow builtins`.

## Workflows, Streaming, Memory & Exit Loops

`internal/workflow` executes typed `SKILL.md` stages or Go-authored graphs (`GoroutinesOrchestrator`, `ConcurrentAgent`,
`Parallel`, `DAG`) with
shared dispatch bounds (`workflow.BoundedExecutor`), working memory, and live streaming (`Engine.RunStream`):

- **Parallel policies, patterns & early exit:** `ParallelPolicy` (`--parallel-policy` or doc `parallel:`) supports
  `all` (default), `fail_fast` (cancels siblings via `context.WithCancelCause` on first hard failure), and
  `best_effort` (keeps partial results; `workflow.BestEffort` + `MinSuccess`); `workflow.Options.Timeout` is the wall
  clock a fan-out's members share. `internal/workflow` adds typed `GoroutinesPool`,
  `Waves`, `Tournament`, `LeafWith`, `LoopWith` (`LoopOptions`: bound, timeout, `Until`, `NextBase`; the result's
  `Loop` holds the `status.LoopExit` and round count) and `ProviderSlots` + `Spillover`; `workflow.AsStep` composes
  sub-workflows and
  `Engine.Consolidate` folds leaf outputs. Handlers may return `workflow.ErrEarlyExit` to skip downstream stages
  cleanly; `StageTimeout` and `Timeout` bound stage and overall wall-clock execution.
- **Non-blocking streaming (`Engine.RunStream`):** decouples producers via an ordered coalescing `streamSink` forwarder
  so slow consumers never block stages and `Wait()` abandons unread channels without leaking; `Stream.AsReader` exposes
  a streaming `io.Reader`. Options: `WithBufferSize(n)` (default `64`; `--buffer-size`), `WithFlushInterval(d)`
  (`--flush-interval`), `WithTextOnly()` (`--text-only`), and `WithStreamTimeout(d)` (`--timeout`).
- **Codegraph memory, working memory & pluggable backends:** `internal/tools/codegraph` syncs each repo's architecture
  map to `memory/codegraph/<repo>.md` (background `/_graph/sync` + `memory graph`), surfaced via 1-hop graph recall
  (`bank/graph.go`) and `memory recall --graph`. `bank.WorkingMemory` layers session-scoped notes over read-only
  `bank.Store` with LRU `SetMaxSessions` eviction and copy-on-write `ForkSession`/`CommitSession` isolation across
  `fan_out` slices (`--auto-memory`, `--session`). Optional `internal/dbsqlx` backends (`sqlite`, `chromem`, `pgvector`,
  `memory` via `CLAUDE_MEMORY_PROVIDER`) add token-budgeted RAG `BuildContext` and `GetHistory`.
- **Doc-configured exit loops (`loop:` frontmatter):** any workflow `SKILL.md` may declare
  `loop: {max_iter, until: [When...], unchanged: <ref>}`, executed inside one `Engine.Run` / `Engine.RunStream`:
  - Passes `iteration` (1-based `int`) and `prev` (previous round outputs) as input vars.
  - Stops on `until`, repeated `unchanged` ref, or `max_iter` (`status.LoopExit`: `max_iter`, `until`, `unchanged`,
    `stage_failed`, `error`, `canceled`). `--max-iter` and `--until` override/append to the doc block.
- **Examples:** `claude-code workflow run evaluate-code --var fix=true --format tree`,
  `claude-code workflow run <skill> --format stream --text-only --flush-interval 100ms`,
  `claude-code workflow eval all --format tree`.

## Error Handling & Performance

- **Structured tool errors:** `capability.ToolError` carries `Code`, `Tool`, `Message`, `Suggestion`, `Details`, and
  `Inner` across canonical codes (`ErrNotFound`, `ErrInvalidArgs`, `ErrExecute`, `ErrTimeout`, `ErrAuth`,
  `ErrRateLimit`, `ErrTransient`, `ErrUnavailable`).
- **Classifiers:** `toolset.IsToolError`, `toolset.IsRetryable` (`ErrTimeout`, `ErrRateLimit`, `ErrTransient`),
  `toolset.IsFatal`, `toolset.ErrorCodeOf`, `toolset.SuggestionOf`, and `ToolError.ErrorKind() status.ErrorKind`.
- **Repo performance strategies** (details and Go rules: [golang/references/performance.md](../../skills/golang/references/performance.md)):

| Area | Repo primitive | Strategy |
| --- | --- | --- |
| **Streaming** | `workflow.Engine.RunStream` (`WithBufferSize`, `WithFlushInterval`, `WithTextOnly`) | Stream long runs; size buffers (25–50 UI, 64 default, 200–500 batch), coalesce deltas, drop verbose payloads |
| **Concurrency** | `workflow.DAG`, `workflow.Parallel` (`ParallelFailFast`), `workflow.BoundedExecutor`, `parallel.Map` | Run independent work concurrently under shared caps; fail fast when one error invalidates siblings |
| **Early exit** | `workflow.ErrEarlyExit`, `when:` guards, `review run --no-llm` | Short-circuit downstream stages and gate LLM passes behind cheap (~50ms, \$0) pure-Go pre-passes |
| **Tooling** | `toolset.NewRegistry` (`RegisterLazy`, `WithTimeout`, `WithMaxConcurrentTools`, `WithToolCaching`) | Lazy single-flight init, bounded TTL caching on `Idempotent && Cacheable` tools, lazy MCP mounting |
| **Memory** | `bank.WorkingMemory` (`SetMaxSessions`, COW `ForkSession`), `bank.OpenReadOnlyContext`, `dbsqlx` | Bound session/history/recall bytes, run parallel RO recall/stale checks, `defer Close()` resources |
| **LLM calls** | `route.Overlay` (`tier`, `effort`), single-pass batch stages | Pick `fast` tier for mechanical tasks; batch small related items instead of N separate dispatches |
| **Benchmarks** | `make bench` (`internal/workflow`, `internal/tools/toolset`, `internal/bank`) | Measure DAG, fan-out, stream coalescing, fail-fast, tool caching, and recall before tuning |
