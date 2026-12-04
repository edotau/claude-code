# Survey of Go agent projects: ideas worth taking

Date: 2026-12-04. Source: the Artificial Intelligence section of `github.com/avelino/awesome-go` (43 projects), plus
AgenticGoKit, noodle, Orca and Google's elephant-goldfish-model, read from their repositories and docs. One cited
claim per research report was checked against the source file and matched; items marked "README only" were not
checked in code.

Nothing here is a dependency decision except where it says so. The rule for dependencies is in
[2026-12-04-rulings.md](2026-12-04-rulings.md).

## Ranked ideas

| # | Idea | From | Area in the new harness | Evidence |
| --- | --- | --- | --- | --- |
| 1 | One driver interface: start, resume, input, stop the current turn, terminate, kill, wait; optional abilities found by type assertion | hotplex `internal/worker/worker.go` | drivers | code checked |
| 2 | Small provider interface (2–3 methods) plus optional capability interfaces, and a generic `As[T]` that sees through wrappers | ferro-labs ai-gateway `providers/core/contracts.go`; trpc-agent-go; goai | provider, proxy | code checked |
| 3 | Classified provider errors (reason, status, retry-after) and a per-provider circuit breaker that honours Retry-After, with an error class that never trips it | agent-sdk-go; web-researcher-mcp `internal/circuit/breaker.go` | proxy fallback, web search | code checked |
| 4 | Checkpoint after each step, resume from the last one, a fixed event vocabulary | zenflow (`ResumeFlow`, atomic JSON per run and step); Aetheris SDK; langgraphgo | orchestration | code read |
| 5 | Declarative step options: depends-on, condition, on-failure policy, concurrency cap | zenflow `spec/v1`; noodle `orders.json` | workflows | code and YAML checked |
| 6 | Budget as reserve-then-release: hold worst-case spend, settle after the call | otellix `budget.go` | usage and budgets | code checked |
| 7 | Declarative output filters (`match`, `inject`, `streams`, `pipeline` of actions), pure Go | snip | shell-output wrapper | schema and types read |
| 8 | Call edges tagged with a confidence tier; unresolvable calls dropped; receiver and interface calls resolved offline with `go/packages`; implements edges | gleann `internal/graph` | codegraph | code read |
| 9 | Recall by reciprocal rank fusion of keyword, vector and recency ranks (k = 60, weights 1.0 / 1.0 / 0.5) that still works with no embedder; decay by time since last access | graymatter `pkg/memory` | memory | code read |
| 10 | Official MCP Go SDK with typed tool registration | `modelcontextprotocol/go-sdk` | tools | signatures read |
| 11 | Onion-style `WrapModel` / `WrapTool` hooks; tool schemas generated from Go structs | Genkit Go; goai | hooks, tools | code read |
| 12 | Restart scope (failed step only, or step plus dependents) with a sliding-window restart budget | routex `internal/supervisor` | orchestration | code read |

## Smaller items

- Two-phase mailbox read (`Unread` then `MarkRead`, which reports ids already consumed) and a per-step lock so a send
  cannot race a close: zenflow `internal/router`.
- Parallel results written to pre-sized slots and folded in declaration order, so fan-in does not depend on which
  leaf finishes first: crewai-go `crew.go`.
- A session pinned to one provider key by rendezvous hashing, with no state table, to keep prompt caches warm:
  GoModel `internal/providers/keyring.go`.
- A failed tool result passed to the model without using up a retry: golem.
- MCP tools declared as one table of specs with read-only, destructive and idempotent flags: miro-mcp-server.
- Prompt switched from argv to stdin past 100 KiB; raw vendor JSON kept beside typed fields in each event:
  claude-code-go.
- Loaded-but-never-fired report for skills and MCP servers, from transcripts: skillreaper (README only).
- Task and attempt as separate records, with both ids on every completion; a decision gate that blocks one task
  until answered: Orca.
- A failed reviewer is retried once and then recorded as "not run", never as zero findings; reviewers start with
  fresh context and only the supplied material: elephant-goldfish-model.

## Dependencies worth taking, when their feature is built

| Module | For | Note |
| --- | --- | --- |
| `github.com/modelcontextprotocol/go-sdk` | MCP servers and clients | preferred over `mark3labs/mcp-go`, which pulls test and cast libraries into the main module |
| `github.com/BurntSushi/toml` | reading and writing vendor TOML | needed for any TOML to JSON conversion |
| `golang.org/x/tools/go/packages` | exact call and implements edges in the codegraph | offline, no cgo |
| `github.com/philippgille/chromem-go` | vector recall, only if embeddings are wanted | zero dependencies; MPL-2.0; flat search only |
| OpenTelemetry SDK | a standard trace exporter | most surveyed gateways and SDKs export through it |

## Dropped under the no-new-restriction rule

Four ideas ranked highly in the research are new gates and were not taken: allow / review / block on every tool call
(AegisFlow), a read-only action gate before credentials are attached (cynative), a before-tool hook used as a
permission gate (goai), and trust pinning of third-party filter files by hash (snip).

## Not worth pursuing

- Unrelated to a coding harness: jargo, Smeldr, genieacs-mcp, semantic-search.
- Wrong shape: dakera-go (client for a separate server), KafClaw (needs Kafka), LocalAI and Ollama (servers, not
  libraries), whole gateway applications as dependencies.
- Licence: thermal and aflare are AGPL; ideas only.
- Frameworks that run model calls in-process (AgenticGoKit, langchaingo, Genkit, trpc-agent-go) are sources of
  interface shape, not dependencies: this harness launches vendor CLIs and an agent server.

## Lessons about layout

- None of the surveyed SDKs or gateways registers plugins by blank import; they use explicit constructors or one
  list file. AgenticGoKit is the exception.
- The most maintained projects are one module with many small packages.
- Every recovery path read (Aetheris, aflare, langgraphgo) lacks a run-level exclusion, so two resumes of one run can
  both proceed; zenflow serialises per-step resumes in-process only. A resume design here must supply its own.
