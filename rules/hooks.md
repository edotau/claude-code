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
`docs/reference/hook-details.md` → safety-scan.

1. Attribution: blocks AI-attribution footers (`CLAUDE.md` hard rule 3).
2. Deny rules: blocks denied commands and protected-path writes; uncertain interpreter writes ask.
3. CLAUDE.md: main session only; leaves return an exact proposed edit (owner, 2026-11-24; R13).
4. New lint suppression: asks main, denies agents; prefer refactoring (owner, 2026-11-24; `safety/suppress.go`).
5. Whole-suite tests: blocked in agents; main's linked-worktree run runs as typed with a note
   (owner, 2026-11-30: zero blocks); leaf policy is stricter (owner, 2026-11-26; R16; `safety/suitegate.go`).
6. Read-only review: blocks edit-tool/Bash writes; inspect-only forms pass.

- **safety-scan — PreToolUse:** enforces the six rules above.
- **rtk-rewrite — Bash pre:** rewrite only if all gates allow both forms; veto/error/timeout fails open.
  Codex/OpenCode env-altered calls pass; Pi code mode bypasses; Claude rewrites all permission modes without
  `permissionDecision`. **bash-timeout — Claude Bash pre:** only raises wait timeout; never blocks.
- **docs-placement — write/edit/Bash pre:** redirects a stray new markdown Write or notes it; never blocks, and a
  panic, timeout or bad payload fails open. A first plan draft missing template headings gets them as a note.
  **docs-plan — post/Stop:** mirror/file approved plans; Bash ticks async;
  scratch verification only, red stays open, coverage never ticks. Ready tasks get context, not a block.
- **dispatch-effort — Agent/Task/Workflow pre:** retype pi to coworker; Codemode:off selects Claude, on/only may
  select coworker; whole-line header, not command flag. Pin tier model/effort, label, slots and recall together.
- **dispatch cap / slots:** machine (4 × CPUs, memory), nested and per-account caps (24 unless profile overrides);
  excess slot spawns unrecorded; nested cap breaches refuse terminally.
- **dispatch-failure / dispatch-workflow / dispatch-stop — failure/post/stop:** retire slots, report receipts or
  running/missing external dispatches; never hold leaf Stop.
- **dispatch-handback — handback pre:** wait ≤13s; attach receipt/running note, no Bash poll limits.
  Relay whose asked agent never ran: refuse twice, then deliver `BLOCKED:`. Deferred named-task checks queue for
  main with commit suggestion, never an executed pass receipt.
- **memory-update — Stop:** detached steward/update, never blocks; **memory-start / memory-recall /
  memory-compact / memory-end:** lifecycle per `persistent-memory.md` → Who writes what.
- **format-stop — Stop:** format only session's dirty cwd edits; missing tools note.
- **review-simplicity — edit post:** advisory introduced findings; **review-handback / review-notified — result:**
  last UNFIXED drives fix-now context, never blocks. **review-grep-exit — Bash failure:** explain, never block.
  **review-decide — Stop:** main-only once, loop-protected R28 decision reminder.
- **msg-inbox / msg-inbox-start — prompt/start:** unread posts are peer information, never block.
  **paths-resolve — prompt:** existing path/Windows/WSL resolution.
- **guidance-recall / guidance-path — prompt/edit/Bash:** session-deduped SQLite guidance recall; a shell command
  that starts with a `rules/manifest.json` trigger command gets that trigger's sections; never blocks (R40).
- **codex-agent-route / codex-routing-result / codex-routing-start / codex-subagent-start:** Codex only.
- **secrets-out / secrets-end — Bash post/end:** Claude-only, equal-byte vault masking, never block.
- **web-tavily — web post:** launch settings only, preserve filters; missing key/errors keep original results.
- **worktree-create / worktree-remove:** seeded ledger creation; remove only clean trees/merged branches.
  **worktree-clean-end — end:** remove merged clean idle lanes that did work, keep fresh lanes, never block.
- **worktree-busy — prompt:** notices/audits/divergence once, no peer-session notice.
  **worktree-fixnow — Stop/prompt/git notice:** main interactive; active owner: investigate/recommend/wait;
  idle: fix/log/raise later. No owner-data deletion/new restrictions (R40); never blocks tools.
- **stuck-leaf watchdog — busy/reminder:** main-only; resume dead job once, never restart/cancel;
  silent live jobs only reported. Healthy jobs get bounded progress context.
- **worktree-claim — edit/post Bash async:** dirty written/staged claims, never block; non-Claude agents sync.
  **worktree-claim-check — edit/Bash pre:** peer/live-checkout notices only, never refuse stage/commit;
  infra fails open with warning.
- **lane-land / lane-land-queue — leaf stop/job end/prompt:** detached judge queues ready/held/staged lanes;
  never touches live checkout. Main lands listed commands; `workflow-tree.md` → Worktrees.

Spawn mod: `docs/reference/hook-details-state.md` → dispatch-effort and spawn mod.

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
