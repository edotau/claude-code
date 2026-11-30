---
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

| Group | Purpose |
| --- | --- |
| safety | Bash safety gate |
| rtk | Command-output rewriting; `rules/standards/rtk.md` |
| docs | Placement, plan template/copies/ticks |
| dispatch | Spawn model, slots, recall |
| paths | Windows/WSL prompt paths |
| msg | Unread `agents msg` posts as context |
| memory | Focus/recall, handoff/update |
| format | Format this session's dirty edits |
| review | Advisory edit findings and R28 hand-back/decision handling |
| worktree | Create/remove, ledger, claims, notices |
| lane | Detached landing or queue |
| secrets | Mask vault credentials in output and transcripts |
| web | Tavily post-processing of web results |
| codex | Child routing and log |

- One synchronous event entry reads once, budgets groups, recovers panics and merges results.
  Module flags select one; all selects non-agent-only groups with applicability.
- Safety runs separately so other groups cannot delay a block.
- Async PostToolUse runs Bash plan ticks/claims after tool return; notes arrive later.
  Keep the sync Bash matcher for dispatch hooks; install the async entry per settings-management.
- No per-group switch or skip: declared groups run; fix a misbehaving module narrowly or delete its spec and handler.

Telemetry records event/module/outcome/duration/session-id prefix/tool/rule/verdict and per-step `legs` (fixed
step names; memory-start), never command/path/brief/secrets.
Day files in `state/harness/hooks/` retain 14 days, cap at 16 MiB and mark dropped rows.
Doctor reports seven-day fires, denies, overruns and p95; a dropped tail is not evidence of inactivity.

## Applicability by agent

`settings.SpecsFor(agent, surface)` is authoritative: native hook files, hosted headless runs, in-process plugins.
Codex/Copilot/agy lack ask, so ask becomes deny; other hooks are advisory unless marked blocking.

- **Claude/native:** non-agent-only groups plus launch-settings web and safety-claude-edit; blocking pretools,
  context-injecting post/prompt hooks.
- **Codex/native:** safety, docs placement, claims/checks, paths, recall, rtk, codex routing, memory start/update/end.
  Pretools block; apply_patch claims too.
- **Copilot/native:** safety, docs placement, claims/checks, paths, recall, memory start/update/end and format-stop.
  Pretools block.
- **Gemini/agy/native:** safety, docs placement and claims/checks block; no rtk rewrite.
  Plan mirror/tick, simplicity, memory start/update and format/reminder also run.
  SessionStart injects a system step; Stop block means continue; PostToolUse notes do not reach the model.
- **OpenCode/hosted:** docs/paths/memory/format/review advisory; safety/placement run through the plugin.
  Pure mode is refused while a pretool gate is bound; Stop/SessionEnd require an observed tool call.
- **OpenCode/plugin:** safety/placement/claim-check block, then rtk rewrite; claims run detached after edits.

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
Judge typed and on-disk spellings. Details: `rules/harness/pi-carried.md` → Pi.

## Event → hook matrix

Safety policy follows; mechanism details for named hooks are in
`skills/subagent-workflows/references/hook-details.md` and `hook-details-state.md`.

`safety-scan` has six rules and applies them to every agent, leaves included. Rules 1 to 3, 5 and 6 check
each Bash call:

1. Attribution: an AI-attribution footer in a commit, merge or tag message, or a PR title or body, blocks (`CLAUDE.md`
   hard rule 3).
2. Deny rules: a command matching a `permissions.deny` rule in `~/.claude/settings.json` (template fallback) blocks,
   `sudo` per `Bash(sudo:*)`; so does a write to a path an `Edit(...)` deny glob covers; an interpreter script that
   only may write one asks. Forms and glob semantics: `hook-details.md` → safety-scan.
3. CLAUDE.md: main session only (owner, 2026-11-24; R13). A subagent (payload `agent_id` or a dispatch id) that
   writes, moves, links or removes any `CLAUDE.md` is blocked and told to hand back the exact path and edit; a
   user-started Pi is the main session. Claude's edit tools reach it through the `safety-claude-edit` launch layer;
   shapes: `hook-details.md` → safety-scan.
4. Lint suppression (owner, 2026-11-24; `internal/hooks/safety/suppress.go`): an edit that ADDS a lint or type-check
   suppression marker asks in the main session (refactor is the default; approve only a disproportionate fix) and
   denies an agent, which hands the line back in `UNFIXED` with its reason. Existing lines, Bash and `.md`/`.mdx` never
   count. The main session's ask needs the owner's `safety-scan` matcher to name
   `Bash|Write|Edit|MultiEdit|NotebookEdit`. Markers and ask layout: `hook-details.md` → safety-scan.
5. Whole-suite test run (owner, 2026-11-26; `internal/hooks/safety/suitegate.go`): blocks in any agent and any linked
   worktree; the main session in the main checkout and every narrowed run (one package, `-run`, a test file, `-k`)
   pass. Patterns: `hook-details.md` → safety-scan.
6. Read-only review (`internal/hooks/safety/safety.go`): a dispatch whose brief header is `Mode: read-only review`
   is blocked from every write, by edit tools or Bash, including `git apply`, `git am` and `patch` (inspect-only
   forms such as `--check` pass). `claude-code doctor probe [--agent <name>]` checks this gate.

A leaf gets no exception from any rule; invocation matching, block wording and audit logging: `hook-details.md` →
safety-scan.

- **safety-scan — PreToolUse:** enforces the six rules above.
- **rtk-rewrite — Bash PreToolUse:** `rules/standards/rtk.md`; rewrite only when all gates allow both forms.
  Fail open on veto/error/timeout; Codex/OpenCode env-altered calls pass. Pi code mode bypasses it.
  - **Config:** `rtk make install` renders `config.toml` with telemetry off and `exclude_commands` for
    `go vet`, `go test -v`, `go test -list`.
  - **Per agent:** claude/codex/opencode use the `rtk-rewrite` hook; copilot its SDK shell tool; pi PATH shims.
    agy (gemini) gets awareness text only. `claude-code doctor` shows one rtk row per agent.
  - **Awareness (agy, in GEMINI.md):** prefix external programs, leave builtins bare; use `rtk bypass <cmd>` for
    exact output, `rtk recall <hash>` for elided output; skip rtk in code mode.
  - **No `No hook installed` banner:** launches and harness rtk calls set `RTK_SUPPRESS_HOOK_WARNING=1` and
    `RTK_TELEMETRY_DISABLED=1`.
- **bash-timeout — Claude Bash PreToolUse:** raise foreground ask/wait/result-follow timeout to job timeout +10s,
  capped at 600000ms; never lower a larger setting or block. Long waits need shorter polling.
- **docs-placement — write/edit/Bash PreToolUse:** `documentation.md` → Placement; ordinary leaf Bash blocks become
  notes, but Plan-agent placement still blocks. First plans need template headings.
- **dispatch-effort — Agent/Task/Workflow PreToolUse:** retype pi to coworker; Codemode:off selects Claude,
  on/only may select coworker. Header must occupy a whole line, not a command flag.
  Pin unpinned models/effort by TaskTier, correct labels, claim slots and add recall in one updatedInput.
- **dispatch cap / slots:** machine bounds (4 × CPUs, memory) and nested dispatch caps (`rules/harness/agent.md` →
  Caps) limit fan-out; the per-account 24 (a profile's `concurrency` overrides) spreads leaves evenly across providers
  and profiles (D28). Excess slot spawns are unrecorded, while nested cap breaches refuse terminally. Description is
  resolved `<model>: <task>`; `agents label <type>` computes it; auto labels peek.
- **dispatch-failure / dispatch-workflow / dispatch-stop — failure/post/stop:** retire slots, attach finished receipts
  or note running/missing external dispatches; never hold a leaf stop.
- **dispatch-handback — SubagentHandback PreToolUse:** wait at most 13s, attach finished receipts or a running note;
  never impose Bash poll limits; refuses (twice, then delivers `BLOCKED:`) a relay hand-back whose asked agent never
  ran. Named plan tasks get their deferred checks queued for main (`verify <id>: queued for main batch`) plus a commit
  suggestion, not an executed pass receipt.
- **docs-plan — one module on PostToolUse `Write|Edit|ExitPlanMode|Bash` (Bash async) and Stop**, by the tool it gets:
  Write/Edit mirrors to a dated file in the plan home (`documentation.md` → Placement) from first write (slug from
  Suggested slug or H1, shared lock);
  ExitPlanMode files the approved text, adds a missing checklist, verifies and removes the draft; outside plan mode a
  plans-root draft is moved to the dated home and deleted, and Stop only names leftover drafts once, never writing a
  plan; Bash ticks commits per `workflow-tree.md` rule 3. Verify in scratch; red stays open; coverage never ticks.
  Ready tasks get context, never a block. Autofill claims ready briefs while slots remain and sends one detached
  ask batch through overlay at sonnet tier (R35); `HARNESS_AUTOFILL=off` stops it. Its Stop slot hosts the watchdog.
- **memory-update — Stop:** never blocks; detached update plus handoff at `HARNESS_CONTEXT_STEWARD_PCT` (default 75,
  zero mutes), once per threshold crossing, at most three spawns; failed spawn names manual memory update.
- **format-stop — Stop:** session's dirty cwd edits, newest 50; repo format/fmt per file, pyproject chain,
  then gofmt/ruff/prettier/shfmt. Markdown uses mdsmith including plans/memory; missing tools only note once.
- **review-simplicity — Write/Edit post:** at most eight introduced comment/complexity/smell/Markdown findings.
- **review-handback / review-notified — Agent result / task notification:** last UNFIXED line drives fix-now context;
  none is quiet; absent line asks main to read. Never blocks.
- **review-grep-exit — Bash failure:** explain no-match exit 1 and count-check handling; never block.
- **review-decide — Stop:** main-only, once, on an unanswered fix/review question or unquoted fixed ask;
  stop_hook_active prevents loops (R28).
- **memory-start / memory-recall / memory-compact / memory-end:** lifecycle: `persistent-memory.md` → Who writes what.
  Recall uses up to two bodies/three pointers in 900 chars, at least four prompt terms and two–three matching terms.
  Start lists up to five recent open plans; compact waits at most 75s for steward within its 90s budget.
- **msg-inbox / msg-inbox-start — prompt / SessionStart (gemini):** unread `agents msg` posts as context, marked
  peer information; none is silent; never blocks.
- **paths-resolve — prompt:** report existing paths; translate Windows/WSL.
- **codex-agent-route / codex-routing-result / codex-routing-start / codex-subagent-start:** Codex only.
- **secrets-out / secrets-end — Bash post / SessionEnd:** Claude-only, never block; mask vault credentials
  at equal byte length in output and ended transcripts/subagents/tool results; ended files wait 30s unmodified.
- **web-tavily — web post:** Claude launch settings only, never persisted; preserve domain filters.
  Databricks search already ran in proxy. Missing TAVILY_API_KEY/errors keep original results; 25s budget.
- **worktree-create / worktree-remove:** create under worktrees with baseRef, env seeds and ledger;
  remove only clean trees and merged branches.
- **worktree-clean-end — SessionEnd:** remove merged clean idle lanes that did work; keep fresh lanes, never block.
- **worktree-busy — prompt:** drain notices and report audits/divergence once; no peer-session notice.
- **worktree-fixnow — Stop/prompt/git notice:** main interactive only; unclaimed current-checkout failures are
  directives. Owner present within `HARNESS_FIXNOW_IDLE` (default 10m, typed prompts only): investigate,
  recommend and wait. Idle: fix, log found/done/rejected in memory reports, raise at next owner message.
  Deleting owner data or adding restrictions always waits. Never blocks tools; Stop combines block reasons.
- **stuck-leaf watchdog — busy/reminder:** main-only, at most once/minute; detect dead, overdue/silent,
  post-relay running or uncollected jobs. `HARNESS_WATCH_AGE` defaults 10m scaled by tier;
  `HARNESS_WATCH_SILENCE` defaults 5m. Resume a dead job with session id once, never restart/cancel it.
  `HARNESS_WATCH=off|false|0` disables; dry only names the resume. Healthy jobs get bounded progress context.
- **worktree-claim — edit/post Bash async:** record dirty written/staged paths in hook claims; never block.
  Codex/Copilot/Gemini run synchronously.
- **worktree-claim-check — edit/Bash pre:** note peer-held dirty edits; never refuse staging/commits.
  WORKTREE_MODE=lanes also notes tracked live-checkout edits; infra failures allow with warning.
- **lane-land / lane-land-queue — leaf stop / background job end (carried too) / prompt:** a detached worker
  judges the lane once the leaf or job finishes and queues it: ready (finished, `UNFIXED: none`, no
  safety/hookspec/settings path) or held with its reason (a cut-off job names
  `agents ask --retry <id> --recover --runner pi|cli`). It never touches the live checkout; every prompt lists
  queued lanes with their `worktree land --resolve-agent pi <lane>` command, and the main session lands them. See
  `workflow-tree.md` → Worktrees.

**dispatch-effort and spawn mod:** `harness_spawn:ready` plus session id marks readiness; query computes changed
description/prompt/type/model without claims or recall. With the marker, pretools only emit recall, while required
type rewrites remain pretool (host validates types before spawn). Marker expires after seven days.
`mods/dispatch-spawn` loads with slash-usage via CLAUDE_CODE_PLUGIN_DIRS; doctor reports missing setup.
Without the mod, including headless/other CLIs, hooks rewrite normally.

## Authoring a gate

1. Trigger on checkable transcript/file facts, never self-report.
2. Name instructions and the evidence artifact in the block.
3. Release only on evidence (mtime, receipt, exit).
4. Cap Stop gates with visible fail-open. Input gates reject and allow retries.
   Infra fails open; Blocks hooks fail closed on panic, timeout or bad payload.

Test block, evidence-release and cap paths. Live probes read payloads from data files, not quoted command text;
tally allow/ask/block. Permission rules live in settings; ask beats allow.

## Hook performance and contract

Measure before and after: `claude-code doctor hooks --days N` ranks hooks by the seconds a day the user waits
(`wait=`; `async=` ran after the tool returned), and `claude-code review bench --ab OLD,NEW --stdin <payload> --count 30
-- hook <Event> --<module>` times two binaries interleaved on one payload and exits 1 when their output differs.
Automated hook work changes cost only (R27).

1. Loosen only; new Blocks hooks need owner approval (R13). Flag blocked leaves first; loosen for recurring false
   positives only (`skills/subagent-workflows/SKILL.md` → Gotchas).
2. Auto-fix deterministic problems; deny only when code cannot decide.
3. Use narrow matchers and rare events; wildcard/per-edit/per-prompt processes cost every call.
4. Set Spec Budget (default 5s); use `core.HookContext(name)` and shorter I/O waits, degrading on expiry.
5. Prompt modules run concurrently; detach slow work and deliver notes later.
6. Cache content-derived results by file/commit/prompt hash under state; never cache decisions across sessions.
7. Independent handlers merge in declaration order; keep dependencies inside one module.
8. Only core.Result writes stdout; logs go to stderr. Follow host block encoding.
9. Be idempotent on retry/resume/concurrency; key appends by session.
10. Read credentials via vault verbs, never inherited env; log no command/path/brief/secret.
11. Failure policy: Authoring a gate, item 4.

Debug with doctor, telemetry and a saved-payload single-module replay; read status/output separately.
