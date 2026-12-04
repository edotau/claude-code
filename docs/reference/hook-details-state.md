---
when: inspecting worktree, docs, memory, secrets, or watchdog hook mechanics
paths:
  - "internal/hooks/**"
  - "internal/platform/settings/hookspec.go"
---
# Hook details (2) — worktree, docs, memory, secrets and watchdog hooks

Mechanism detail for the hooks listed in Event → hook matrix, plus dispatcher and event contracts.
Safety-scan, rtk and additional dispatch mechanics are in `docs/reference/hook-details.md`.

## worktree-claim-check

Notes dirty files claimed by live sessions or sibling leaves; never refuses an edit, stage or commit for a claim.
`WORKTREE_MODE=lanes` adds advisory tracked-file notices in the live checkout and once per session in other primary
checkouts (an interactive session from a main checkout already starts in its own `quick-<id>` lane).
Dead owners' claims are removed; process start tokens distinguish pid reuse. Git calls also receive drained notices
and divergence context. Implementation: `internal/hooks/wthook/claimcheck.go`.
Coordination: `skills/using-git-worktrees/references/shared-checkout.md`.

## worktree-claim

Claims cover codex `apply_patch` headers, Copilot `toolArgs.path` and OpenCode `args.filePath`; a move claims both
names, a delete its path; an edit the vendor reports failed claims nothing. Each line records the owner's start token,
so a file whose pid was reused is dropped. A non-Claude agent's line inside a dispatch carries the dispatch id as
`agent_id` (read from the running dispatch record when the hook lacks the env), and `worktree commit` there treats a
claim stamped with it, or filed by its own CLI process, as that leaf's own. Write|Edit|MultiEdit stays synchronous;
Bash runs in the async entry (`rules/hooks.md` → Groups and the dispatcher)

## docs-placement

Besides Write/Edit targets it checks `apply_patch` headers and Bash write targets. A new `*plan*.md` at a repo root or
in `docs/` is rewritten to the dated plans home (denied with the fix where the host cannot rewrite). A Claude first
write to a native plan draft that lacks only `# Plan:` or `## Tasks` is rewritten with a note; any other first write
lacking the `docs/templates/plan.md` headings is denied, listing them. A leaf's Bash block becomes allow + note.

## docs-plan

A commit on the trunk of the primary checkout starts one detached `plan tick --verify` per plan for the open tasks its
`Task: <plan-slug> <id>` trailers name (`claude-code plan status`), in any plan. It runs each task's `verify:` (the
allowlist is under dispatch-handback) plus the scoped gate on that sha in a scratch checkout and ticks the green ones; a
shape-refused `verify:` ticks on the gate with a note, red stays open with the failing command and tail; with no trunk,
nothing ticks and one line says so. Only the main session's verified `worktree commit --task` ticks; coverage prints one
candidate per task (recent or claimed plans) and writes nothing; draft mirrors and struck tasks never tick. A lane, a
feature branch or a detached HEAD ticks nothing; a lane commit ticks when it reaches main (the owner's commit of
the landed diff with `Task:` trailers, or the hook sees in the HEAD reflog a fast-forward or merge commit land on main,
whatever the call printed or a later command did; `plan tick --range` otherwise). The Stop reminder's partials
record (one shared lock) is no longer written.
`claude-code clean` sweeps obsolete `*.partial.lock` files older than one day

## memory-update

Context steward first: at ≥`HARNESS_CONTEXT_STEWARD_PCT` context (default 75; `0` mutes only the handoff) it spawns a
detached `claude-code memory update` that also writes `handoffs/<date>-session-<id8>.md`
(the hook-chosen path, kept in the marker), silently, once per crossing and only with no background task, subagent
marker or live dispatch; pending or running jobs are rechecked under the stamp lock and count as covered (a dip below
the threshold re-arms). No prompt and no continuation: compaction is `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE`. Then the
memory update, weighing edits and user turns (2 turns = 1 edit); it never blocks Stop. A failed spawn prints a
NOT-saved note naming `claude-code memory update` at once; each of the next two Stops retries the spawn once (3 spawns
in all), a Stop whose retry succeeds is silent, and the note shows once more at the cap (SessionEnd/PreCompact retry
too)

## memory-start

The focus is the bank's Current Focus, Blockers, Next Steps and In Progress; the `memory search` pointer appears when
`memory/index.md` exists; the `plans open:` line gives each plan's slug, ticked/total and next task id. The repaired
`projects/<slug>/memory` links to the store root. On `clear` it reports the compaction record, the newest
model-written handoff under 24 h, then the session's generated one; on `compact` it injects this session's own
steward handoff body first (budgeted within the 9,500-character context cap, with its path and a truncation notice),
then the record and the pointers (`docs/reference/memory-details.md` → Who writes what)

## memory-compact

Runs concurrently: dispatches the background update for uncovered edits (plus a record under `state/harness/compact/`)
and starts the steward handoff job when this session has none fresh, bounding steward stamp-lock acquisition by the
hook context; it waits up to 75 s for a completed, full-session-verified handoff (a timeout or failure is a stderr
line). The fact-only handoff holds git state, this session's dispatches, the newest rulings and pointers.
SessionStart(compact) then injects the steward handoff's body

## secrets-out

Matches exact and encoded forms of vault values, with no shape pass; no match returns nothing. A vault read not done
within 3/4 of the 2 s budget masks credential shapes instead, with a stderr note and a user-visible message naming the
cause (at most once a minute); a failed read leaves `state/harness/hooks/secrets-down`, and for the next minute calls
skip the vault read

## secrets-end

The job is `hook SessionEnd --secrets-end-job`; a path outside `projects/` or through a link is refused; one pass runs
at a time (`state/harness/hooks/secrets-end.lock`), and counts are logged to `secrets-end.log`

## stuck-leaf watchdog

The age limit scales by the job's `Tier:` (`fast` 0.5x, `deep` 2x). Runs `agents watch`'s classifier over this
session's jobs and adds each line once per job and reason. "Uncollected"
means no Bash call has read the finished job (`dispatch-workflow` marks it). The resume is `agents dispatch --session <id>
--background` with a fixed continuation prompt; a silent live job is only reported. Markers live in
`state/harness/watch/`

## worktree-busy

Prints no peer-session notice (owner, 2026-11-26). It drains this session's notices (`state/harness/notices/`, ≤5)
and, in a shared checkout diverged from its upstream, adds one line per HEAD/upstream pair.

## pi-guard

Pi has no prompts and no sandbox: its tools are the guard-registered file/shell tools plus typed harness actions; the
authoritative inventory is `internal/driver/pi/pi.go` → `guardToolsFor`. The guard registers and judges them via
`claude-code hook PreToolUse --pi-guard` (`safety-scan` for bash), and owner-only actions depend on the contract; do
not maintain a second tool count here. Only an explicit allow runs the tool, on the judged path; `HARNESS_HOOK_*` is
ignored there. Mapping, path rules and fail-closed behavior: `rules/hooks.md` → Pi · plugin. A pi ask
carries no permission policy, like any agent (R30); `make` and the live check stay with the main session.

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
11. Failure policy: `rules/hooks.md` → Authoring a gate, item 4.

Debug with doctor, telemetry and a saved-payload single-module replay; read status/output separately.

## Dispatcher groups and agent applicability

`settings.Registry` defines group order; safety-edit, safety-claude-edit, web and codex are agent-only.

| Group | Purpose |
| --- | --- |
| safety | Bash safety gate |
| rtk | Command-output rewriting; `rules/rtk.md` |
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

`settings.SpecsFor(agent, surface)` is authoritative.

- **Claude/native:** non-agent-only groups plus launch-settings web and safety-claude-edit; blocking pretools,
  context-injecting post/prompt hooks.
- **Codex/native:** safety, docs placement, claims/checks, paths, recall, rtk, codex routing, memory start/update/end.
  Pretools block; apply_patch claims too.
- **Copilot/native:** safety, docs placement, claims/checks, paths, recall, memory start/update/end and format-stop.
  Pretools block.
- **Gemini/agy/native:** safety blocks; docs placement and claims/checks only note; no rtk rewrite.
  Plan mirror/tick, simplicity, memory start/update and format/reminder also run.
  SessionStart injects a system step; Stop block means continue; PostToolUse notes do not reach the model.
- **OpenCode/hosted:** docs/paths/memory/format/review advisory; safety/placement run through the plugin.
  Pure mode is refused while a pretool gate is bound; Stop/SessionEnd require an observed tool call.
- **OpenCode/plugin:** safety blocks, placement and claim-check note, then rtk rewrite; claims run detached after edits.

## Dispatcher telemetry

Telemetry records event/module/outcome/duration/session-id prefix/tool/rule/verdict and per-step `legs` (fixed
step names; memory-start), never command/path/brief/secrets.
Day files in `state/harness/hooks/` retain 14 days, cap at 16 MiB and mark dropped rows.
Doctor reports seven-day fires, denies, overruns and p95; a dropped tail is not evidence of inactivity.

## Event → hook matrix

`safety-scan` — PreToolUse — enforces six rules, in this order; full matching and exceptions:
`docs/reference/hook-details.md` → safety-scan. The other hooks are listed with their mechanics in Event mechanics below.

1. Attribution: blocks AI-attribution footers (`CLAUDE.md` hard rule 3).
2. Deny rules: blocks denied commands and protected-path writes; uncertain interpreter writes ask.
3. CLAUDE.md: main session only; leaves return an exact proposed edit (owner, 2026-11-24; R13).
4. New lint suppression: asks main, denies agents; prefer refactoring (owner, 2026-11-24; `safety/suppress.go`).
5. Whole-suite tests: blocked in agents; main's linked-worktree run runs as typed with a note
   (owner, 2026-11-30: zero blocks); leaf policy is stricter (owner, 2026-11-26; R16; `safety/suitegate.go`).
6. Read-only review: blocks edit-tool/Bash writes; inspect-only forms pass.

Spawn mod: dispatch-effort and spawn mod, below.

## Event mechanics

These list every event's hooks and expand `rules/hooks.md` → Event → hook matrix without changing event policy.

- **rtk-rewrite — Bash PreToolUse:** `rules/rtk.md`; rewrite only when all gates allow both forms.
  Fail open on veto/error/timeout; Codex/OpenCode env-altered calls pass. Pi code mode bypasses it.
  Claude rewrites in every permission mode, including auto, without `permissionDecision`.
  Configuration and per-agent mechanics: `docs/reference/hook-details.md` → rtk-rewrite.
- **bash-timeout — Claude Bash PreToolUse:** raise foreground ask/dispatch/wait/result-follow timeout to job timeout +10s,
  capped at 600000ms; never lower a larger setting or block. Long waits need shorter polling.
- **docs-placement — write/edit/Bash PreToolUse:** `rules/documentation.md` → Placement; it redirects
  or notes and never blocks, Plan-agent writes included; a panic, timeout or bad payload fails open.
  First plans get the template as a note.
- **dispatch-effort — Agent/Task/Workflow PreToolUse:** retype pi to coworker; Codemode:off selects Claude,
  on/only may select coworker. Header must occupy a whole line, not a command flag.
  Pin unpinned models/effort by TaskTier, correct labels, claim slots and add recall in one updatedInput.
- **dispatch cap / slots:** machine bounds (4 × CPUs, memory) and nested dispatch caps (`rules/agent.md` →
  Caps) limit fan-out; per-account 24 (a profile's `concurrency` overrides) spreads leaves evenly across providers
  and profiles (D28). Excess slot spawns are unrecorded, while nested cap breaches refuse terminally. Description is
  resolved `<model>: <task>`; `agents label <type>` computes it; auto labels peek.
- **dispatch-failure / dispatch-workflow / dispatch-stop — failure/post/stop:** retire slots, attach finished receipts
  or note running/missing external dispatches; never hold a leaf stop.
- **dispatch-handback — SubagentHandback PreToolUse:** wait at most 13s, attach finished receipts or a running note;
  never impose Bash poll limits; refuses (twice, then delivers `BLOCKED:`) a relay hand-back whose asked agent never
  ran. Named plan tasks get their deferred checks queued for main (`verify <id>: queued for main batch`) plus a commit
  suggestion, not an executed pass receipt.
- **docs-plan — PostToolUse `Write|Edit|ExitPlanMode|Bash` (Bash async) and Stop:**
  Write/Edit mirrors to a dated file in the plan home (`rules/documentation.md` → Placement) from first write
  (slug from Suggested slug or H1, shared lock). ExitPlanMode files approved text, adds missing checklist, verifies
  and removes draft. Outside plan mode a plans-root draft moves to dated home and is deleted; Stop names leftover
  drafts once, never writes a plan. Bash ticks commits per `rules/workflow-tree.md` rule 3.
  Verify in scratch; red stays open; coverage never ticks. Ready tasks get context, never a block.
  Autofill claims ready briefs while slots remain and sends one detached ask batch through overlay at sonnet tier
  (R35); it exists only in a `-tags autofill` build, where `HARNESS_AUTOFILL=off` stops it. Its Stop slot hosts the
  watchdog.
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
- **memory-start / memory-recall / memory-compact / memory-end:** lifecycle:
  `docs/reference/memory-details.md` → Who writes what. Recall uses up to two bodies/three pointers in 900 chars,
  at least four prompt terms and two–three matching terms. Start lists up to five recent open plans;
  compact waits at most 75s for steward within its 90s budget.
- **msg-inbox / msg-inbox-start — prompt / SessionStart (gemini):** unread `agents msg` posts as context, marked
  peer information; none is silent; never blocks.
- **paths-resolve — prompt:** report existing paths; translate Windows/WSL.
- **guidance-recall / guidance-path — prompt / Bash|Write|Edit (advisory):** query pre-tokenized SQLite FTS5
  `state/harness/instruction/guidance.db` configured by `rules/manifest.json` (`claude-code index --write`);
  deduped per session (`guidance/seen`, cleared on compact); never blocks (R40). A prompt is searched for its rarest
  words (stopwords and words in over half the sections dropped); a section needs two of them when the prompt has three
  or more, a score of at least half the best hit's, and at most two sections come from one file by words alone.
  Path rules arrive at the edit, not at the prompt. `triggers` in the manifest (`commands`, `sections`) load named
  sections when a Bash command starts with a listed command, after `rtk`, env assignments and `-C <dir>` are stripped
  from each `&&`/`;`/`|` part; an untriggered command costs one manifest read (0.05 ms measured).
  Ranking corpus: `TestRankingCorpus` in `internal/agent/instruction`.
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
  Deleting owner data or adding restrictions is denied (R40). Never blocks tools; Stop combines block reasons.
- **failures queue (`internal/cli/failures_queue.go`):** the failures log is the queue (owner D3, thin). Each record
  carries a job state (`queued|running|done|failed`) and job id, shown by `failures ls`. Before listing, a sweep files
  each `lost` dispatch record that names a repo once (`dispatch_lost <agent> <id>`) and settles a running record from
  its job's dispatch record (ok → done, else failed; no record → failed), only while it still holds that job; a write
  it cannot save is a stderr note. Nothing launches on its own: `failures claim <id> --dry-run` prints the recipe
  (claim, `worktree create fail-<id>-<suffix>`, `agents dispatch --background --tools` in that lane with the brief on
  stdin, then `failures claim <id> --job <job-id>`), and `--job` claims and records the job under one lock.
- **stuck-leaf watchdog — busy/reminder:** main-only, at most once/minute; detect dead, overdue/silent,
  post-relay running or uncollected jobs. `HARNESS_WATCH_AGE` defaults 10m scaled by tier;
  `HARNESS_WATCH_SILENCE` defaults 5m. Resume a dead job with session id once, never restart/cancel it.
  `HARNESS_WATCH=off|false|0` disables; dry only names resume. Silent live jobs are only reported.
  Healthy jobs get bounded progress context.
- **worktree-claim — edit/post Bash async:** record dirty written/staged paths in hook claims; never block.
  Codex/Copilot/Gemini run synchronously.
- **worktree-claim-check — edit/Bash pre:** note peer-held dirty edits; never refuse staging/commits.
  WORKTREE_MODE=lanes also notes tracked live-checkout edits; infra failures allow with warning.
- **lane-land / lane-land-queue — leaf stop / background job end (carried too) / prompt:** a detached worker
  judges lane once leaf/job finishes and queues it: ready (finished, `UNFIXED: none`, no safety/hookspec/settings
  path) or held with reason (cut-off job names `agents dispatch --retry <id> --recover --runner pi|cli`).
  A lane finishing while land lock is held queues `staged` and starts drainer. Never touches live checkout;
  every prompt lists queued lanes with `worktree land --resolve-agent pi <lane>`; main lands them.
  See `rules/workflow-tree.md` → Worktrees.

## dispatch-effort and spawn mod

`harness_spawn:ready` plus session id marks readiness; query computes changed description/prompt/type/model without
claims or recall. With marker, pretools only emit recall, while required type rewrites remain pretool (host validates
types before spawn). Marker expires after seven days.
`mods/dispatch-spawn` loads with slash-usage via CLAUDE_CODE_PLUGIN_DIRS; doctor reports missing setup.
Without mod, including headless/other CLIs, hooks rewrite normally.
