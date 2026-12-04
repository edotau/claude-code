# Standing Requirements

Record owner requirements here or in the owning rule before implementing them. Enforced rules stay one-line pointers;
operational dispatch detail lives in `skills/subagent-workflows/references/dispatch-policy-details.md` → Standing
dispatch policies.

- **R1 Plan ticks:** a task line is Open `- [ ]`, IN_PROGRESS (`— IN_PROGRESS`, set at dispatch), DONE
  `- [x] … (<hash>)` only after main reads the hand-back and confirms it (`plan task <id> --done --sha <hash>`), or
  CANCELED `- [x] ~~…~~` for changed plans or decided against (`plan task <id> --strike <why>`); a leaf's hand-back
  only says the work is ready to check (`docs-plan`, `worktree commit`, `plan tick --verify`).
- **R2 Dead tasks:** strike invalidated/unknown tasks with cited decision, never delete (`plan task`, `docs-plan`).
- **R3 Techdebt:** one `~/.claude/memory/techdebt/<area>.md` per area.
- **R4 Plans audit:** audit plans <7d old (`memory update`, `update --dream`, `plan tick --audit`).
- **R5 Verify returns:** rerun one claim per return before commit; fully read Haiku/Kimi/fallback work with
  higher-tier other-family review; a confirmed plan-task return ends with its R1 mark at once, not at land.
- **R6 Model mix:** Sonnet authors; waves of 3+ put 1/3 on other families; 2–3 other-family reviewers
  (`dispatch-policy-details.md` → Standing dispatch policies).
- **R7 Databricks:** see R20.
- **R8 Typed model:** no silent swaps; unserved models fail with nearest ids (`errUnserved`).
- **R9 Memory recall:** every brief carries recall (`dispatch-effort`, `startRecall`).
- **R10 File-blocked:** 2+ tasks waiting on one file → split or lane (`lane-orchestrator.md` → Hot file).
- **R11 make:** leaf vs main checks/targets: `quality.md` → Verification Order; leaf fixes include `lint-<kind>`.
- **R12 Dispatch time:** 45m wall default (90m frontier models/tiers), 15m idle stop (`DefaultToolsTimeout`,
  `FrontierToolsTimeout`, `IdleLimit`); `--background` + `agents wait` past 10m; sizing table in
  `dispatch-policy-details.md`.
- **R13 New walls:** new restrictions denied at safety-scan (R40); show permission additions as a table first.
- **R14 Transcripts:** never print secrets (byte counts only); `--secret` is main-only (`secrets-out`/`secrets-end`).
- **R15 No new tests:** none whatsoever (owner, 2026-12-04): never add a `Test`, `Benchmark`, `Fuzz` or `Example`
  function; only repair existing tests broken by a change (compilation, setup or assertions); never file test gaps
  (R39).
- **R16 Test time:** leaves run no tests; suite runs once at head (`quality.md` → Verification Order step 3; R23).
- **R17 Security reviews:** secrets/guard/SSH/sync/exfil go to Gemini first; phrase GPT briefs as robustness/data-loss.
- **R18 Plan first:** multi-part work starts with a dated `docs/templates/plan.md` plan before lanes or dispatch.
- **R19 Mac first:** build and live-check harness changes on Mac; WSL sync is periodic, never a push blocker.
- **R20 Databricks arm:** per-dispatch overlay rotating configured Databricks profiles evenly; Pi first, bounded only
  by machine (`dispatch-policy-details.md` → Standing dispatch policies).
- **R21 Live check, and test size:** live-check every change (R15: no new test); a lane whose changed package's tests
  take >5s still lands and is reported as a `slow:` line (owner,
  2026-12-03: a slow package never stops the line). The 5s limit is multiplied by one-minute load per CPU when that
  is above 1, up to 15s (`dispatch-policy-details.md`).
- **R22 Performance:** measure before/after, keep all checks, fix bench/hook-p95 regressions
  (`dispatch-policy-details.md`).
- **R23 Land commit-ready, test once at land:** edit in worktrees (`WORKTREE_MODE=lanes`), review-loop, land via
  `worktree land` (one land test before the fast-forward); pre-push full build + `make audit` + Mac live-check
  (`lane-land`, `skills/using-git-worktrees/SKILL.md`, `dispatch-policy-details.md`). Owner exception, 2026-12-03:
  the main session works directly on the working branch when the direct-or-lane note says so (`decideRoute`).
- **R24 Fast tier:** builds/gates/mechanical edits use `Tier: fast` + `model:auto`; judgment stays standard/deep
  (`fastTask`).
- **R25 Fix as found:** fix bugs, diagnostics, dead code and stale docs now; report only owner judgments
  (`quality.md` → Completion).
- **R26 Self-validation:** use the harness for real dispatches/reviews and fix finds (R25); no standing token loops.
- **R27 Hook policy:** automated hook/guard edits change cost only; tightening denied (R40), loosening auto-approved.
- **R28 Review loop:** every lane runs `claude-code review loop --fix` once before landing: one round by default (`--rounds`
  up to 3 only when asked; owner, 2026-12-04). A round that leaves findings open exits to main, which fixes them and
  runs one final round; nobody re-runs the loop on the same lane to chase a clean verdict.
  While plan tasks remain it runs in a background subagent and main starts the next task (from the reviewed lane's head
  when the dispatch table makes it depend on that lane), landing only on a clean ledger; with none left, main runs it,
  applies every fix and reports the plan finished after clean review, landing and land test (owner, 2026-12-02;
  `skills/evaluate-code/SKILL.md` → Review loop).
- **R29 Broken tests:** `skills/subagent-workflows/references/lane-orchestrator.md` → Broken tests.
- **R30 No agent policy:** dispatched agents/memory jobs carry only `safety-scan` (`dispatch-policy-details.md`).
- **R31 Land on completion:** see R23.
- **R32 Dispatch workflow:** one lane per task (`skills/subagent-workflows/SKILL.md` → Dispatch workflow).
- **R33 Peer coordination:** `agents tree` + `agents msg` immediately on overlaps; work free areas
  (`dispatch-policy-details.md`).
- **R34 Failures are reported, never a stop:** report id/lane/files/stop point; dispatch narrower task instead of
  blocking or extending limits (`dispatch-policy-details.md`).
- **R35 Hook model cap:** automatic fill caps at sonnet or equivalent; announce higher-tier needs to main.
- **R36 Two schemas:** `principles.md` → One overlay key table.
- **R38 No refusals between agents:** no locks/waits/refusals between sessions; coordinate live holders, inherit
  inactive/stalled work (`dispatch-policy-details.md` → Standing dispatch policies).
- **R39 No tests as techdebt:** never file missing/proposed tests as techdebt; R15 allows no new test, so drop it.
- **R40 No new restrictions:** drop any proposed deny/block/refusal/hold/ask/gate/wait/threshold/restored guard even
  inside numbered approvals (`safety-scan` denies for all sessions); removing restrictions/adding allows is
  auto-approved (`dispatch-policy-details.md` → Standing dispatch policies). Owner-made exceptions: R15, R41, R42.
- **R41 New tests need the owner's yes:** R15 allows none; `worktree land` refuses a lane that adds a test function
  (`Test`, `Benchmark`, `Fuzz`, `Example`) unless the owner gives an explicit yes (`--allow-new-tests`); a moved or
  rewritten test keeps its
  name and passes, a new name needs the yes; so does a package with edited test files whose whole test run then
  takes over a quarter and over a second longer than at the lane's base (owner, 2026-12-03; `checkNewTests`,
  `slowerTests`).
- **R42 Writer registry at land:** a lane that changes non-test Go also runs `./internal/platform/schemas` in its land
  test, so a file writer missing from `testdata/writers/<pkg>.txt` holds the lane (owner, 2026-12-03;
  `withWritersCheck`; `change-protocol.md` item 5).
