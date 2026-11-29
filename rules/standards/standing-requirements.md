# Standing Requirements

Record owner requirements here or in the owning rule before implementing them. Once enforced, shorten to a pointer
naming the enforcer; remove prose only when enforcement makes it redundant.

- **R1 Plan ticks:** verified main commits tick named active-plan tasks after `verify:` and scoped gate pass; lane
  commits mark pending landing. Enforced by `docs-plan`, `worktree commit --task`, `plan tick --verify`.
- **R2 Dead tasks:** strike invalidated tasks with a cited decision (`plan task <id> --reason <r> --evidence <c>` or
  `DECISION: … strikes: <plan-slug> <id> (<reason>)`), never delete or leave open. Enforced by `plan task`, `docs-plan`.
- **R2 Unknown state:** strike with a comment; move to the backlog plan (do now) or techdebt.
- **R3 Techdebt:** one `~/.claude/memory/techdebt/<area>.md` per area.
- **R4 Plans audit:** audit plans under 7 days old. Enforced after `memory update` unlock and in `update --dream`.
- **R4 Boilerplate:** for prior-day plans, tick built process steps or strike when all build tasks are struck. Enforced
  by `plan tick --audit`.
- **R5 Verify returns:** rerun one claim of each return before committing (CLAUDE.md guideline 3); package tests: R32.
- **R5 Cheap authors:** fully read Haiku, Kimi and fallback-relay work; get higher-tier, other-family review.
- **R6 Model mix:** Sonnet authors; waves of 3+ put a third on other families (count resolved model, not CLI).
  Reviewer is another family with a ready account, else Claude one tier above the author, labelled same-family
  (`ask.ReviewerFor`; R5 applies). Rotate external agents by strength; GPT defaults to sol by alias.
  Job mapping: `skills/subagent-workflows/SKILL.md` → Leaf types.
- **R7 Databricks:** see R20.
- **R8 Typed model:** no silent swaps; unserved models fail with nearest ids; reports name the model. Enforced by
  `errUnserved`; retry policy remains prose.
- **R9 Memory recall:** every brief carries recall. Enforced by `dispatch-effort` and ask's `startRecall`.
- **R10 File-blocked:** when 2+ tasks wait on one file, split it or propose a lane
  (`skills/subagent-workflows/references/lane-orchestrator.md` → Dispatch table, Hot file).
- **R11 make:** `quality.md` → Verification Order; leaf fixes include `lint-<kind>` findings in the harness tree.
- **R12 Dispatch time:** `timeout` is wall time, 45m by default, no maximum; a run with no stream event and no token
  flow for 15m stops as idle (`DefaultToolsTimeout`, `IdleLimit`). An end on either limit is reported with what it
  left (record, lane, files, stop point), never taken over by rule (R34); split tasks rather than extend. Past Bash's
  10m cap use `--background` and `agents wait`.
- **R13 Guard walls:** `safety-scan` blocks deny matches, AI attribution, a subagent's CLAUDE.md write (leaves hand
  back the edit) and lint/type suppressions (ask in main, deny in agents): `hooks.md`.
- **R13 New walls:** new restrictions need the owner's yes; show permission additions as a table first.
- **R14 Transcripts:** never print secrets (byte counts only); `--secret` is main-only. Enforced by credential
  redaction and `secrets-out`/`secrets-end`.
- **R15 Plan tests:** default to basic feature tests (seconds); defer long tests to dream. Enforced in templates and
  dream Phase 5c.
- **R16 Test time:** leaves run no test; tests run once at the final step (`quality.md` → Verification Order).
- **R17 Security reviews:** secrets/guard/SSH/sync/exfiltration reviews go to Gemini first. GPT briefs ask about
  robustness and data loss, not attacks, to avoid vendor-filter refusals.
- **R18 Plan first:** multi-part work starts with a dated `docs/templates/plan.md` plan before lanes or dispatch.
- **R19 Mac first:** build and live-check harness changes on Mac. WSL sync is periodic (session end or
  Linux/WSL-specific changes), never a push blocker.
- **R20 Databricks arm:** per-dispatch, never stored; prefer overlay provider databricks with the configured Databricks
  profiles in rotation (enforced by `agents ask` overlay `provider`). Most leaves run Pi first (Claude in-context if
  refused) or carried asks; unflagged agents keep their pins unless `COWORKER_OVERLAY` overrides.
- **R21 Live before tests:** after coding, live-check main, another repo, /tmp, a subagent and each external agent;
  writing tests beyond the feature's one basic test (under 5 s, guarding a real break) waits for the owner's yes (the
  landing suite run needs none).
- **R22 Performance:** make the same work faster, removing no checks; profile and measure before/after for every
  feature. Profile/fix leaves on bench regressions, doctor hook p95 over budget or slow dispatch; rerun inconclusive
  loaded benchmarks. Enforced in part by post-commit bench and doctor; hook changes affect cost only (R27).
- **R23 Continuous ship:** `CLAUDE.md` hard rule 4; tests run once, at the head (owner, 2026-11-28); a finished lane
  lands uncommitted or queues for main. The `agents msg` fix exchange is coordination, not a gate. Added restrictions
  wait for approval. Enforced by `lane-land`.
- **R24 Fast tier:** builds/gates, predetermined edits and renames/moves use `Tier: fast` and overlay `model:auto`
  (exclude Codex on Databricks); judgment stays standard/deep (R5). Enforced by `fastTask`.
- **R25 Fix as found:** fix bugs, diagnostics, dead code and stale docs now within the owner's priority; no asks or
  parked findings. Nonblocking out-of-scope finds go in one short list; report only owner judgments with
  recommendations (`quality.md` → Completion).
- **R26 Self-validation:** use the harness for real dispatches/reviews/audits/queries and fix what it finds (R25). No
  standing token-spending loops; `review bench --loop` needs owner approval per change's packages.
- **R27 Hook policy:** automated work on hooks, guards and permissions changes cost only, never allow/block policy.
  Seek what more can safely be allowed; tightening needs the owner's explicit request.
- **R28 Review loop:** `claude-code review loop` (default 1 round, other model family) on the merged diff; land bar in
  `quality.md` → Completion. Enforced by the round ledger.
- **R29 Broken tests:** `quality.md` → Completion.
- **R30 No agent policy:** dispatched agents and memory jobs carry no permission policy; only `safety-scan` applies
  (`agent.md` → Dispatch behavior).
- **R31 Land on completion:** see R23.
- **R32 Dispatch workflow:** one lane per task; `worktree land` is the sign-off gate (one collector review per R28).
  Enforced by `land`/`lane-land`; `skills/subagent-workflows/SKILL.md` → Dispatch workflow.
- **R33 Peer coordination:** message holders of needed files/plans/areas immediately (`ListAgents`, `SendMessage`),
  record holdings/landing times in the plan, work free areas, and re-check after their estimate. Never idle on peers
  or edit files they hold.
- **R34 Failures are reported, never a stop:** a failed or budget-ended dispatch (time/tokens/output/context) is
  reported with its record id, lane, files and stop point. No stored state refuses a dispatch or sends work to the
  main session; the session dispatches a new, narrower task to another agent or route (owner, 2026-11-26).
- **R35 Hook model cap:** automatic fill is capped at sonnet or equivalent/lower tier regardless of plan; announce
  tasks needing more to main. Other hook dispatches keep their models.
- **R36 Two schemas:** `principles.md` → One overlay key table.
