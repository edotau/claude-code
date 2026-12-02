---
scope: harness
when: editing hook specs, hook handlers, or safety-scan rules
paths:
  - "internal/hooks/**"
  - "internal/platform/settings/hookspec.go"
---
# Hooks System

`$HOME/.claude/bin/.hookd <Event> [--<module>|--all|--async]` runs hooks; `claude-code hook <Event>` also works.
`make compile` builds both with `bin/.build-stamp`; non-hook verbs or stamp mismatch hand over to claude-code.
Safety treats both binaries alike.

Declare hooks only in `internal/platform/settings/hookspec.go` (one Spec per invocation); handlers live in
internal/hooks. Change both, install projections, hand-edit existing Claude settings (`settings-management.md`).
`claude-code agents sync` renders native hooks/configs; `agents sync --check` detects a stale render.

## Groups and the dispatcher

`settings.Registry` defines run order; safety-edit, safety-claude-edit, web and codex are agent-only.

Group catalog and agent coverage: `docs/reference/hook-details-state.md` → Dispatcher groups and agent applicability.

- One synchronous event entry reads once, budgets groups, recovers panics and merges results.
  Module flags select one; all selects non-agent-only groups with applicability.
- Safety runs separately so other groups cannot delay a block.
- Async PostToolUse runs Bash plan ticks/claims after tool return; notes arrive later.
  Keep the sync Bash matcher for dispatch hooks; install the async entry per settings-management.
- No per-group switch or skip: declared groups run; fix a misbehaving module narrowly or delete its spec and handler.

Telemetry: `docs/reference/hook-details-state.md` → Dispatcher telemetry; never log command/path/brief/secrets.

## Applicability by agent

`settings.SpecsFor(agent, surface)` is authoritative: native hook files, hosted headless runs, in-process plugins.
Codex/Copilot/agy lack ask, so ask becomes deny; other hooks are advisory unless marked blocking.

Native pretools block; Gemini has no rtk rewrite, Stop block means continue, post notes do not reach model.
OpenCode hosted hooks are advisory except plugin safety; pure mode refuses bound pretool gates,
and Stop/SessionEnd require observed tool calls. Plugin safety, placement and claim-check run before rtk;
Claims detach; per-agent coverage is in the group reference above.

**Pi · plugin:** only safety-scan, through the guard's seven tools and `hook PreToolUse --pi-guard`.
It ignores `HARNESS_HOOK_*`, normalizes Pi paths and uses canonical payload fields with agent pi.
Only an allow response with its path runs; ask, malformed replies or errors block.
No permission prompts/sandbox; no built-in tools. Guard load failure leaves no tools, pinned Pi version and per-dispatch
load nonce are required, and package-added tools block; realpath matching handles symlinked run dirs.
Bash alone reaches safety-scan; docs-placement and claim-check are not Pi modules.

| Pi | bash | edit | write | read | grep | find | ls |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Hook | Bash | Edit | Write | Read | Grep | Glob | Read |

Normalize leading @, tilde and Unicode spaces; refuse file URLs/unreproducible forms.
Judge typed and on-disk spellings. Details: `rules/agent.md` → Pi.

## Event → hook matrix

Budgets/thresholds/controls: `docs/reference/hook-details-state.md` → Event mechanics.
Safety/rtk/dispatch: `docs/reference/hook-details.md`.
`safety-scan` applies to every agent, leaves included. Full matching/exceptions:
`docs/reference/hook-details.md` → safety-scan. Per-event hook list and spawn mod:
`docs/reference/hook-details-state.md` → Event → hook matrix.

## Authoring a gate

1. Trigger on checkable transcript/file facts, never self-report.
2. Name instructions and the evidence artifact in the block.
3. Release only on evidence (mtime, receipt, exit).
4. Cap Stop gates with visible fail-open. Input gates reject and allow retries.
   Infra fails open; Blocks hooks fail closed on panic, timeout or bad payload.

Test block, evidence-release and cap paths. Live probes read payloads from data files, not quoted command text;
tally allow/ask/block. Permission rules live in settings; ask beats allow.

## Hook performance and contract

Automated hook work changes cost only (R27); new Blocks hooks need owner approval (R13).
Measurement commands and implementation checklist:
`docs/reference/hook-details-state.md` → Hook performance and contract.
