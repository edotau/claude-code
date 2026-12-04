# Dispatch policy details

## Overlay

- For the single overlay key catalogue (Go types, launch acceptance, child inheritance and tightening), the two-step
  implementation boundary and source precedence, see `rules/overlay.md`. For route and fallback
  precedence, see `rules/providers.md` → Routing precedence. `--job`/`--background`/`--batch` relaunches
  carry the document; `--retry` replays the recorded workspace unless a typed overlay names a provider. `--host`
  refuses a non-empty env layer, as does `--live`. Interactive launches read the env layer; no route is inherited (a child
  picks from the pool), while an explicit `--overlay` may supply launch routing. Env layer: `set` values may be `@secret:<NAME>`
  (harness-internal secrets refused); a `set` name the launch already sets for its route is refused (`--env` still
  overrides); endpoint, proxy and TLS names (`*_BASE_URL`, `*_API_BASE`, `*_ENDPOINT`, `*_GATEWAY_URL`, `*_PROXY_URL`,
  `*_CA_CERT`, `DATABRICKS_HOST`, `HTTP(S)_PROXY`, `ALL_PROXY`, TLS overrides, `NODE_OPTIONS`) are refused in `set`,
  `keep` and `unset`, as are agent-config locations (`OPENCODE_CONFIG`, `CODEX_HOME`, `COPILOT_HOME`, `HOME`,
  `GH_CONFIG_DIR`, …): use overlay `provider` and `profile`; `keep` refuses credential and `HARNESS_*` names,
  `unset` `HARNESS_*` names
  (`HARNESS_KEEP_ENV` stays the escape hatch). `--env` / `--keep-env` are its one-line shorthand (the same
  endpoint/proxy/TLS refusals; credential names in `--keep-env`, ask and interactive).

## Code mode and rtk details

- **Code mode (`CODEMODE=off|on|only`):** set by a launcher, `--codemode`, vault `CODEMODE`, or the agent's vendor
  variable. Dispatch precedence: typed `--codemode` > vault `CODEMODE` > off where the route supports it
  (`rules/overlay.md`). `claude-code agents codemode on|off|status` controls this session; its explicit
  `off` overrides process/vendor mode. `on`/`only` disables rewriting by hook, shims and `rtkwrap.ForModel`; children
  keep their own mode.
- **As typed (veto list):** the `rtk-rewrite` hook leaves commands it cannot decide bare; its own veto table (`go vet`,
  `go test -v|-list`, machine-readable flags, value-printing git subcommands) lives in
  `internal/platform/rtkwrap/veto.go`.

## Standing dispatch policies

Operational detail moved from `rules/standing-requirements.md` so always-loaded prompts stay compact:

- **R6 Model mix:** Sonnet authors (fast work: R24); waves of 3+ put a third on other families (count resolved model,
  not CLI), spread evenly (R20). Reviewers are 2 to 3 other families with a ready account
  (`skills/evaluate-code/SKILL.md` → Review loop), else Claude one tier above the author, labelled same-family
  (`ask.pickReviewers`; R5 applies). Rotate external agents by strength; GPT defaults to `sol` by alias. Job mapping:
  `../SKILL.md` → Leaf types.
- **R12 Dispatch time:** `timeout` is wall time: **45m** default (`DefaultToolsTimeout`), **90m** automatic for
  frontier models/tiers (`FrontierToolsTimeout`: `fable`, `opus`, `astra`, `argon`, or `Tier: frontier`), no maximum.
  `IdleLimit` (**15m** with zero stream events and zero token flow) catches wedged runs, and upstream
  `responseHeaderTimeout` is **5m** so long frontier reasoning does not prematurely fail over. Size explicit
  `--timeout` / batch `timeout` by task shape (never set short 10–15m wall caps on frontier work):
  - Quick single-file / fast-tier edit or ballot: `15m`–`20m` (observed 45s–2m)
  - Standard multi-file edit or scoped review: omit (`45m` default; observed 2m–7m)
  - Frontier review, multi-worktree orchestration or deep refactor: omit (`90m` auto) or `60m`–`120m`; use
    `--background` + `agents wait` past Bash's 10m cap. An end on either limit follows R34.
- **R20 Databricks arm:** per-dispatch, never stored. Prefer overlay provider `databricks` rotating configured profiles
  evenly (D28; `profile:auto` picks fewest-used): most leaves run Pi first (Claude in-context if refused) or carried
  Databricks asks; unflagged agents keep their pins unless `COWORKER_OVERLAY` overrides. Fan-out is bounded only by the
  machine (4 × CPUs, memory), never by a fixed count.
- **R21 Live before tests, and test size:** after coding, live-check main, another repo, `/tmp`, a subagent and each
  external agent. R15's basic test per feature (guarding a real break) is optional, runs under 5 s and is written in a
  follow-up commit after suite, build and audit are green; tests beyond it, and any test over 5 s, wait for the
  owner's yes (the land test needs none); a changed package over 5 s (one with a changed file in its own
  directory; importers never trip it) lands and is reported as a `slow:` line.
- **R22 Performance:** make the same work faster without removing checks; profile and measure before/after for every
  feature. Profile/fix leaves on bench regressions, doctor hook p95 over budget or slow dispatch; rerun inconclusive
  loaded benchmarks. Hook changes affect cost only (R27).
- **R23 Land commit-ready, test at the head:** every tracked edit (main included) happens in a worktree
  (`WORKTREE_MODE=lanes` default; launcher creates `quick-<id>` from a main checkout, never `--worktree`;
  `WORKTREE_MODE=off` and lane flags skip it). Lanes pass build, `go vet`, lint and R28 review loop; `worktree land`
  runs one uncached test over changed + importing packages before the fast-forward, lands commits without asking or
  full build/audit, and holds a red lane (nothing lands red); failures go to the lane's session over
  `agents msg` (R38); larger failures go back to a worktree. An owner's in-session "no commits" leaves lanes
  unlanded. Pre-push requires green full build (`macOS`, `GOOS=linux` build, `GOOS=windows` vet) and `make audit`
  (`worktree checks --passed`), then Mac install/live-check (WSL periodic per R19).
- **R30 No agent policy:** dispatched agents and memory jobs carry no permission policy; only `safety-scan` applies
  (`rules/agent.md` → Dispatch behavior). It blocks deny matches and AI attribution (`rules/hooks.md`),
  keeps `CLAUDE.md` writes main-only (leaves hand back the edit) and denies lint/type suppressions to agents
  (main asks).
- **R33 Peer coordination:** find holders with `claude-code agents tree` and message them with `claude-code agents msg`
  immediately. Record holdings and landing estimates in the plan, work free areas and re-check after the estimate; never
  idle on peers or edit files they hold.
- **R34 Failures are reported, never a stop:** report failed or budget-ended dispatches (time/tokens/output/context)
  with record id, lane, files and stop point. No stored state refuses a dispatch or pulls work to main; dispatch a new,
  narrower task to another agent or route, splitting tasks rather than extending limits.
- **R38 No refusals between agents:** nothing between agents or sessions refuses, locks out or waits (landing, collapse,
  lane holds, claims, peer edits, plan locks, queue holds). Report overlaps with holder; coordinate with live holders
  over `agents msg`, inherit/finish/commit inactive holders' work. Timeouts/stalls are inherited, never dropped; "not
  mine" is never an answer. Safety-scan guards and pre-push build + `make audit` stay. Within one session, the
  hand-back hook may refuse a relay leaf's `status=self` up to 2 times so the asked agent runs, then delivers
  BLOCKED/unverified (never between sessions).
- **R39 No tests as techdebt:** never file a missing, wanted or proposed test as techdebt (session, review loop or
  memory job); write R15's optional basic test now or drop it. Prefer removing stale tests and folding duplicates over
  adding coverage.
- **R40 No new restrictions:** any proposed restriction, block, refusal, hold, permission tightening, deny rule, ask
  prompt, gate, wait, threshold or restored guard is denied by default — even inside a numbered approval; drop the
  restricting part and name it "dropped: adds a restriction". External agents match internal permissions. Safety-scan
  denies such edits in every session (main included). Removing a restriction or adding an allow is auto-approved (R27).
  Existing guards (`safety-scan` deny matches, pre-push build + `make audit`) stay.
