# Standing Requirements

Record owner requirements here or in the owning rule before implementing them. Once enforced, shorten to a pointer
naming the enforcer; remove prose only when enforcement makes it redundant.

- **R1 Plan ticks:** verified main commits tick named active-plan tasks after `verify:` and scoped gate pass; lane
  commits mark pending landing. Enforced by `docs-plan`, `worktree commit --task`, `plan tick --verify`.
- **R2 Dead tasks:** strike invalidated tasks with a cited decision (`plan task <id> --reason <r> --evidence <c>` or
  `DECISION: … strikes: <plan-slug> <id> (<reason>)`), never delete or leave open; a task in an unknown state is
  struck with a comment and moved to the backlog plan (do now) or techdebt. Enforced by `plan task`, `docs-plan`.
- **R3 Techdebt:** one `~/.claude/memory/techdebt/<area>.md` per area.
- **R4 Plans audit:** audit plans under 7 days old; for prior-day plans, tick built process steps or strike when all
  build tasks are struck. Enforced after `memory update`, in `update --dream` and by `plan tick --audit`.
- **R5 Verify returns:** rerun one claim of each return before committing (CLAUDE.md guideline 3); fully read Haiku,
  Kimi and fallback-relay work and get a higher-tier, other-family review. Test scope: R16.
- **R6 Model mix:** Sonnet authors (fast work: R24); waves of 3+ put a third on other families (count resolved model,
  not CLI), spread evenly (R20). Reviewers are 2 to 3 other families with a ready account (`quality.md` → Completion),
  else Claude one tier above the author, labelled same-family (`ask.ReviewerFor`; R5 applies). Rotate external agents by
  strength; GPT defaults to sol by alias. Job mapping: `skills/subagent-workflows/SKILL.md` → Leaf types.
- **R7 Databricks:** see R20.
- **R8 Typed model:** no silent swaps; unserved models fail with nearest ids; reports name the model. Enforced by
  `errUnserved`; retry policy remains prose.
- **R9 Memory recall:** every brief carries recall. Enforced by `dispatch-effort` and ask's `startRecall`.
- **R10 File-blocked:** when 2+ tasks wait on one file, split it or propose a lane
  (`skills/subagent-workflows/references/lane-orchestrator.md` → Hot file).
- **R11 make:** which checks and make targets a leaf runs and which are the main session's: `quality.md` →
  Verification Order; leaf fixes include `lint-<kind>` findings in the harness tree.
- **R12 Dispatch time:** `timeout` is wall time, 45m default, no maximum; a run with no stream event and no token
  flow for 15m is stopped as idle. Past Bash's 10m cap use `--background` and `agents wait`. Enforced by
  `DefaultToolsTimeout`, `IdleLimit`; an end on either limit follows R34.
- **R13 New walls:** a new restriction, block or permission tightening is denied at safety-scan (R40);
  show permission additions as a table first.
- **R14 Transcripts:** never print secrets (byte counts only); `--secret` is main-only. Enforced by credential
  redaction and `secrets-out`/`secrets-end`.
- **R15 Plan tests:** one basic test per feature, written without asking; the test-size rule is R21. A test gap is
  never filed (R39). Enforced in templates.
- **R16 Test time:** dispatched leaves run no test; main may run a narrowed run in the collector about to land; the
  suite runs once at the head (`quality.md` → Verification Order step 3, `testing-guidelines.md` → Head test; R23).
- **R17 Security reviews:** secrets/guard/SSH/sync/exfiltration reviews go to Gemini first. GPT briefs ask about
  robustness and data loss, not attacks, to avoid vendor-filter refusals.
- **R18 Plan first:** multi-part work starts with a dated `docs/templates/plan.md` plan before lanes or dispatch.
- **R19 Mac first:** build and live-check harness changes on Mac. WSL sync is periodic (session end or
  Linux/WSL-specific changes), never a push blocker.
- **R20 Databricks arm:** per-dispatch, never stored. Prefer overlay provider databricks with the configured
  Databricks profiles in rotation, spread evenly (D28; the auto profile picks the fewest-used one): most leaves run Pi
  first (Claude in-context if refused) or carried Databricks asks; unflagged agents keep their pins unless
  `COWORKER_OVERLAY` overrides. Fan-out is bounded only by the machine (4 × CPUs, memory), never by a count.
  Enforced by `agents ask` overlay `provider`.
- **R21 Live before tests, and test size:** after coding, live-check main, another repo, /tmp, a subagent and each
  external agent. A new test (R15's one basic test per feature, guarding a real break) runs under 5 s; it is written
  in a follow-up commit after the suite, build and audit are green, and one beyond the basic test waits for the
  owner's yes (the head test run needs none). Enforced by the head test, which fails an added test over 5 s.
- **R22 Performance:** make the same work faster, removing no checks; profile and measure before/after for every
  feature. Profile/fix leaves on bench regressions, doctor hook p95 over budget or slow dispatch; rerun inconclusive
  loaded benchmarks. Enforced in part by post-commit bench and doctor; hook changes affect cost only (R27).
- **R23 Land commit-ready, test at the head:** every tracked edit, the main session's included, happens in a worktree
  (`WORKTREE_MODE=lanes` is the default), never uncommitted in the live checkout. A lane runs build, `go vet`, lint and
  the review loop (R28) and fixes what it finds; `worktree land` then tests its changed packages and lands it as commits
  on the head of the local working branch, without asking and without a full build or audit. Tests run once, at the head
  (owner, 2026-11-28): everything landed is tested together once at that head (changed + importing packages) and fixed
  there in new commits; a larger failure goes back into a worktree for its own review, fix and land loop. Landings
  during a run queue one rerun on the newest head, a red run names the lane that broke it, and a push sends the newest
  head that passed (`worktree checks --passed`). When a landing breaks something, the sessions involved say so over
  `agents msg`, agree who takes the fix and keep moving (R38). An owner's in-session "no commits" overrides: lanes stay
  unlanded in their worktrees. A push to origin needs a green full build and `make audit` first, then Mac install/live
  check; WSL follows R19. Added restrictions are denied (R40) (owner, 2026-11-28, 2026-11-29). Enforced by
  `lane-land` and `worktree land` (lane gate, then the queued head test) and by the launcher, which starts an
  interactive session from a main checkout in its own lane (`quick-<id>`, created and entered by the launcher,
  never `--worktree`; `WORKTREE_MODE=off` and the lane flags skip it).
- **R24 Fast tier:** builds/gates, predetermined edits and renames/moves use `Tier: fast` and overlay `model:auto`;
  judgment stays standard/deep (R5). Enforced by `fastTask`.
- **R25 Fix as found:** fix bugs, diagnostics, dead code and stale docs now within the owner's priority; no asks or
  parked findings. Nonblocking out-of-scope finds go in one short list; report only owner judgments with
  recommendations (`quality.md` → Completion).
- **R26 Self-validation:** use the harness for real dispatches/reviews/audits/queries and fix what it finds (R25). No
  standing token-spending loops; `review bench --loop` needs owner approval per change's packages.
- **R27 Hook policy:** automated work on hooks, guards and permissions changes cost only, never allow/block policy.
  Seek what more can safely be allowed; tightening is denied (R40); loosening is auto-approved.
- **R28 Review loop:** every lane runs `claude-code review loop` before it lands (R23); rounds, fix bar, stops and
  land bar: `quality.md` → Completion. Enforced by the round ledger.
- **R29 Broken tests:** `quality.md` → Completion.
- **R30 No agent policy:** dispatched agents and memory jobs carry no permission policy; only `safety-scan` applies
  (`agent.md` → Dispatch behavior). It blocks deny matches and AI attribution (`hooks.md`), keeps CLAUDE.md writes
  main-session-only (leaves hand back the edit) and denies lint/type suppressions to agents (main is asked).
- **R31 Land on completion:** see R23.
- **R32 Dispatch workflow:** one lane per task; `skills/subagent-workflows/SKILL.md` → Dispatch workflow.
- **R33 Peer coordination:** find holders with `claude-code agents tree`; message them with `claude-code agents msg`
  immediately. Record holdings/landing times in the plan, work free areas, and re-check after their estimate. Never
  idle on peers or edit files they hold.
- **R34 Failures are reported, never a stop:** a failed or budget-ended dispatch (time/tokens/output/context) is
  reported with its record id, lane, files and stop point. No stored state refuses a dispatch or sends work to the
  main session; the session dispatches a new, narrower task to another agent or route, splitting tasks rather than
  extending a limit (owner, 2026-11-26).
- **R35 Hook model cap:** automatic fill is capped at sonnet or equivalent/lower tier regardless of plan; announce
  tasks needing more to main. Other hook dispatches keep their models.
- **R36 Two schemas:** `principles.md` → One overlay key table.
- **R38 No refusals between agents:** nothing between agents or sessions refuses, locks out or waits (landing,
  collapse, lane holds, claims, peer edits, plan locks, queue holds). An overlap is reported with its holder; a live
  holder is coordinated with over `agents msg`, an inactive one's work is inherited, finished and committed by the
  session that met it (owner, 2026-11-29). A timeout or stall is never the agent's fault and never a reason to drop
  the work: whoever meets it finishes it. "Not mine" is not an answer: a session asked to clean up or help fix
  another's breakage does it (or, if the holder is live, does it with them), never declines. Safety-scan's guards
  and the pre-push build + `make audit` stay. Within one session's dispatch, the hand-back hook may refuse a relay
  leaf's own (`status=self`) answer up to 2 times so the asked agent runs, then delivers it as BLOCKED/unverified;
  this never applies between sessions (owner, 2026-11-29).
- **R39 No tests as techdebt:** a missing, wanted or proposed test is never filed as techdebt, by a session, a review
  loop or a memory job; a test gap is either written now (R15's one basic test) or dropped. Preferred test work is
  removing stale tests and folding duplicates, not adding coverage (owner, 2026-11-30).
- **R40 No new restrictions:** a change that adds a restriction, block, refusal, hold, permission tightening or deny
  rule is denied by default, whether a session, a leaf, a review finding or a plan proposes it; such proposals are
  dropped, never filed or asked about. It covers ask prompts, gates, waits, thresholds and restored guards too, and an
  approval of an item by number never lifts it: the restricting part is dropped and named "dropped: adds a
  restriction". External agents get the internal agents' permissions, no extra rule. Safety-scan denies such an edit
  for every session, the main session included.
  Removing a restriction or adding an allow is auto-approved: no ask, no prompt (R27). Existing guards stay
  (safety-scan deny matches, the pre-push build plus `make audit`) (owner, 2026-11-30).
