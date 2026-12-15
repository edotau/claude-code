---
scope: global
---

# Principles

Core engineering and communication principles for the `claude-code` harness.

Vocabulary (`agent`, `provider`, `profile`, `model`, `vault`, `abilities`) is defined once, in `CLAUDE.md` →
Vocabulary.

## Communication

- **Clarify assumptions** — state assumptions explicitly; when genuinely ambiguous, ask one standalone question at a
  time covering current behaviour, options, and a concrete recommendation. Name design flaws and simpler alternatives
  up front.
- **Direct and factual** — lead with the outcome; omit filler, praise, and hedging. State exact file paths, symbol
  names, commands, and observed outputs (`rules/quality.md` -> Writing).
- **Decisions carry evidence** — state current behaviour with `file:line` citations, the proposed change, and concrete
  tradeoffs; never present bare picks.
- **Report-only checks (R40)** — checks exit zero unless `--exit-code` is passed (`rules/standing-requirements.md`
  5-6). Loosening a restriction is auto-approved.
- **Re-derive from current code** — treat old plans and notes as hypotheses; verify symbols and callers with
  `claude-code graph` and `rtk rg` before acting.
- **Repository-relative or full paths** — cite exact paths and line numbers (`internal/core/route/overlay.go:18`) so
  every reference resolves unambiguously.

## Code changes

- **Surgical edits** — every diff line traces directly to the request. Do not reformat unrelated code, rewrite
  adjacent comments, or bundle opportunistic refactors. Remove only dead code or orphans your change created.
- **Simplicity first** — no single-use abstractions, speculative flags, or impossible-state checks. Edit existing
  files in place and extend the closest verb, package, flag, or typed `route.Overlay` field.
- **Search before naming** — check [docs/reference/lineage-and-vocabulary.md](../docs/reference/lineage-and-vocabulary.md)
  and [docs/reference/harness-e2e-architecture.html](../docs/reference/harness-e2e-architecture.html) alongside
  `claude-code graph symbol`, `claude-code vault ls env`, and `rules/` before introducing a new verb, symbol, flag,
  stage key, or environment key, and follow [documentation.md → Naming new things](documentation.md#naming-new-things)
  (owner's renames stand, `CLAUDE_CODE_` env prefix, type-stem enum prefixes). State what you reused in the hand-back.
- **Downward layering** — imports flow strictly downward through `internal/assets/layers.toml` (`0 platform` ..
  `13 cmd`). Sibling packages in `isolated` layers communicate through `internal/core/*` interfaces wired by explicit
  constructors, never blank-import side effects.
- **No hardcoded environment names** — read provider, profile, host, and workspace identifiers from the registry or
  caller input rather than hardcoding profile or host names.
- **Typed over composed** — pass typed structs, enums, and `NodeID` / `StageKey` identifiers (`internal/core/*`) and
  let Go construct paths, argv slices, and state records.
- **Schemas first** — an agentic call's input and output (hook payload and reply, brief and hand-back, dispatch
  record, model request field, provider or model quirk) gets a Go type with a `schema` version in `internal/core/*`
  before the code that uses it. Read a payload through its type, never by parsing raw bytes where it is used; a
  missing field is added to the type. Behaviour that must hold every time is Go against that type, not prose in a
  rule or brief. The types follow [AgenticGoKit `internal/`](https://github.com/AgenticGoKit/AgenticGoKit/tree/master/internal)
  shapes, reimplemented for this harness; look there before inventing one.
- **Feedback becomes a hook** — a correction or repeated review finding that a program can check or apply is
  considered for a hook module first (`docs/reference/hooks.md` → Authoring a module); it reports or rewrites and never
  blocks. Prose guidance is what remains when no program can do it.
- **Extend before adding** — before a new hook module, mod, verb, package, type or catalog row, read
  [docs/reference/lineage-and-vocabulary.md](../docs/reference/lineage-and-vocabulary.md),
  [docs/reference/harness-e2e-architecture.html](../docs/reference/harness-e2e-architecture.html), and the existing
  catalog of that kind (`docs/reference/hooks.md` → Modules and events, `mods/`, `claude-code -h`, `claude-code graph symbol`)
  and extend the entry that already owns the event or concern. Add a new one only after showing that none fits, and
  name the entries considered and why each was ruled out in the plan and the hand-back.
- **Single route overlay schema** — launch overlays and dispatch `route` blocks share `internal/core/route.Overlay`
  (`agent`, `provider`, `profile`, `model`, `runner`, `tier`, `effort`, `pool`, `fallback`, `direct`, `env`).
- **Goal-driven verification** — define done as an observable `go build ./...`, `go vet ./...`,
  `claude-code graph check`, and live command check on real input with a negative control.
- **Idempotent operations** — installs, schema reconciliations, indexers, and state writers converge to the same state
  when re-run after interruption.
- **Migrate callers, delete shims** — trace callers with `claude-code graph callers` and update them in the same change
  rather than leaving compatibility adapters behind.
- **Maintenance and cleanup** — delete exact duplicates, fold near-duplicates without dropping owner rulings, repoint
  all links, and keep `memory/` notes synchronized via `claude-code memory reindex`.
