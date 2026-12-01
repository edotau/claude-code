---
when: inspecting worktree, docs, memory, secrets, watchdog, or pi-guard hook mechanics
paths:
  - "internal/hooks/**"
  - "internal/platform/settings/hookspec.go"
---
# Hook details (2) — worktree, docs, memory, secrets and watchdog hooks

Mechanism detail for the remaining ¶ rows of `rules/harness/hooks.md` → Event → hook matrix; safety-scan, rtk and the
dispatch hooks are in `rules/harness/hook-details.md`.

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
Bash runs in the async entry (`rules/harness/hooks.md` → Groups and the dispatcher)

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
then the record and the pointers (`rules/harness/persistent-memory.md` → Who writes what)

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
means no Bash call has read the finished job (`dispatch-workflow` marks it). The resume is `agents ask --session <id>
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
ignored there. Mapping, path rules and fail-closed behavior: `rules/harness/hooks.md` → Pi · plugin. A pi ask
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
11. Failure policy: `rules/harness/hooks.md` → Authoring a gate, item 4.

Debug with doctor, telemetry and a saved-payload single-module replay; read status/output separately.
