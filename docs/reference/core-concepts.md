# Core Concepts

High-level map of the building blocks in `claude-code` and how they compose across the 14-layer architecture
([layers.md](layers.md)). For machine setup and config paths, see [setup.md](setup.md).

## Components at a Glance

| Building block | Primary packages | Responsibility |
| --- | --- | --- |
| **Agents & Runners** | `internal/driver/*`, `internal/dispatch/*`, `agents/*.md` | Execute headless or interactive sessions behind one `subagents.Driver` interface |
| **Routing & Proxy** | `internal/provider/*`, `internal/proxy/*` | Resolve `(agent, provider, profile, model, runner)` routes and bind credentials atomically |
| **Tools & Registry** | `internal/core/capability`, `internal/tools/toolset`, `internal/tools/*/tool.go` | Uniform `FunctionTool` contract, lazy loading, timeouts, middleware, and structured errors |
| **Workflows & Loops** | `internal/flow/workflow`, `internal/tools/skilldoc` | Declarative `SKILL.md` DAGs, fan-out, streaming, and convergent exit loops |
| **Memory Bank** | `internal/core/memo`, `internal/bank` | Shared SQLite + Markdown memory index (`memory/`) recalled across stages |
| **Vault & Masking** | `internal/store/vault`, `internal/hooks/mask` | Encrypted credential/env/overlay store (`state/vault-v1.db`) and output redaction |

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
  [bank/tool.go](../../internal/bank/tool.go)). Heavy domain engines such as `internal/tools/codegraph` keep their own
  dedicated multi-file package so slim binaries (`.hookd <= 27 MiB`, `.rtkwrap < 5 ms`) never pull unrelated code.
- **Thread-safe registry:** `toolset.NewRegistry` ([registry.go](../../internal/tools/toolset/registry.go)) implements
  `capability.ToolInvoker` with functional options:
  - `toolset.WithTimeout(d)` — per-call deadline cap.
  - `toolset.WithMiddleware(mw...)` — composable outside-in wrappers (`toolset.WithRetry(maxAttempts, baseDelay)`).
  - `RegisterLazy(spec, loader)` — defers heavy tool initialization until first `Get`/`CallTool` while keeping `List()`
    and `Names()` fast.
  - `toolset.NewFuncTool[In, Out](spec, fn)` — generic adapter wrapping any typed Go function as a `FunctionTool`.

## Custom Handlers & Builtin Wiring

- **Handler signature:** `capability.HandlerFunc` (`func(ctx context.Context, input string, caps *HandlerCapabilities) (string, error)`)
  receives structured capabilities (`caps.LLM`, `caps.Tools`, `caps.Memory`, `caps.WorkingMemory()`, `caps.SessionID`)
  and registers into the in-process `Engine.Builtins` slot via `workflow.RegisterHandler`.
- **Workflow builtins & lookup order:** builtin stages resolve Go handlers in `Engine.Builtins` first (bound via
  `workflow.RegisterTyped[In, Out]` or `workflow.RegisterHandler`), then fall back to `Engine.Tools` (`*toolset.Registry`).
  `workflow.RegisterTool(reg, tool)` copies a `capability.FunctionTool` into the `Builtins` slot, shadowing any matching
  toolset entry. List both sources with `claude-code workflow builtins`.

## Workflows, Streaming & Exit Loops

`internal/flow/workflow` executes typed `SKILL.md` stages or Go-authored graphs (`Sequential`, `Parallel`, `DAG`) with
shared memory (`workflow.WithMemory` / `MemoryFromContext`) and streaming (`Engine.RunStream`):

- **Doc-configured exit loops (`loop:` frontmatter):** any workflow `SKILL.md` may declare
  `loop: {max_iter, until: [When...], unchanged: <ref>}`, executed inside one `Engine.Run` / `Engine.RunStream` (so
  `--timeout` bounds the whole loop and `include:` nests loops cleanly):
  - Passes `iteration` (1-based `int`) and `prev` (previous round outputs) as input vars.
  - Stops when any `until` expression holds (`until`), when the `unchanged` ref repeats (`unchanged`), or at `max_iter`;
    exit enum values (`status.LoopExit`): `max_iter`, `until`, `unchanged`, `stage_failed`, `error`, `canceled`.
  - `--max-iter` and `--until` override/append to the doc block; `!=` on an absent ref evaluates `false`.
- **Example:** `claude-code workflow run evaluate-code --var fix=true --format tree`.

## Error Handling & Performance

- **Structured tool errors:** `capability.ToolError` carries `Code`, `Tool`, `Message`, `Suggestion`, `Details`, and
  `Inner` across canonical codes (`ErrNotFound`, `ErrInvalidArgs`, `ErrExecute`, `ErrTimeout`, `ErrAuth`,
  `ErrRateLimit`, `ErrTransient`, `ErrUnavailable`).
- **Classifiers:** `toolset.IsToolError`, `toolset.IsRetryable` (`ErrTimeout`, `ErrRateLimit`, `ErrTransient`),
  `toolset.IsFatal`, `toolset.ErrorCodeOf`, `toolset.SuggestionOf`, and `ToolError.ErrorKind() status.ErrorKind`.
- **Built-in performance patterns:**
  - Parallel read-only checks (`simplifyFindings` + `collectLayerViolations`, `diff.PatchID` + static pre-pass, parallel
    `web.Research` page fetches).
  - Caching with explicit invalidation (5m TTL `web.CachedSearcher`; commit-SHA-keyed `reviewPreflightCache` between
    `review.scope` and `review.run`).
  - Lazy tool construction (`toolset.Registry.RegisterLazy`) and bounded concurrency (`order.BoundedExecutor`).
