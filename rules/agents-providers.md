---
scope: global
paths:
  - "internal/core/subagents/**"
  - "internal/driver/**"
  - "internal/dispatch/**"
  - "agents/**"
  - "mods/**"
  - "internal/agents/agents.go"
  - "internal/provider/**"
  - "internal/core/route/**"
  - "internal/core/reach/**"
  - "internal/assets/providers/**"
  - "internal/assets/routing/**"
  - "internal/assets/prices/**"
  - "internal/gateway/gateway.go"
  - "internal/provider/databricks/**"
  - "internal/workflow/**"
  - "internal/platform/paths/**"
  - "internal/cli/paths.go"
  - "internal/cli/workflow*.go"
  - "plans/**"
  - "docs/templates/plan.md"
---

# Agents, Providers and Workflow

## Agents, dispatch and work order

Work order: classify → review → intel → research + plan → refine → dispatch → lane gate → land → doc-sweep →
clean/push; skip phases outside the request. One package or `<= 5` files runs direct or in one lane; 2-3 packages run
as parallel worktree lanes by wave; `4+` packages get a dated plan the main session writes, then wave-dispatched lanes.
Tiers, plans, lanes and the commit steps: [docs/reference/workflow.md](../docs/reference/workflow.md).

- **Goroutines (`mods/dag-flow` + `.hookd` `hooks/guide`):** tasks at `MEDIUM` (2+ packages or 3+ independent steps)
  or `HIGH` (3+ packages, sweeps, multi-wave refactors) are best run as goroutines: single agent through
  `run_goroutines` / `ctx_batch`, or subagent through `claude-code graph split` + disjoint worktree lanes,
  `claude-code workflow run` or `claude-code agents dispatch --mode goroutines`. `mods/dag-flow` shows the goroutines in
  flight (`/dag [status | patterns]`); it never refuses a call.

The roster is [agents/](../agents): `claude.md` is the general worker, `Plan.md` and `Explore.md` replace the host's
own, and `codex.md`, `copilot.md`, `gemini.md`, `opencode.md` only forward to `claude-code agents dispatch`. `qwen`
(Qwen Code) is launch only, on the `magnitude` provider (`claude-code qwen`, `bin/host/magnitude/qwen`). Drivers,
runners, the dispatch record and flags: [docs/reference/agents.md](../docs/reference/agents.md).

| Launch path | Provider and profile | Model |
| --- | --- | --- |
| In-context subagent (`Agent` tool) | The host session's, always | `model:` in `agents/<name>.md` |
| Dispatched leaf (`agents dispatch`) | The agent's pin, or `--pool`, `--provider`, `--profile` | `--model` or `--tier` |

- Work for another provider than the host's goes through `agents dispatch`; a dispatch never inherits the host's.
- Owner default (2026-12-07): fan-out leaves, and any dispatch asked for on Databricks, pass `--pool databricks`.
- Owner default (2026-12-22): a session on its own Anthropic sign-in sends delegated coding, research and review
  through `agents dispatch --pool databricks`. The in-context `Agent` tool bills the host's plan; keep it for work that
  needs the session's own tools or context, and say `in-context` in that brief.
- Owner default (2026-12-24): that offload is automatic while the worker pools are up. The `guide` hook tells an
  in-context `claude` worker of a first-party session to run its brief as one Databricks dispatch (`<relay>`), and
  adds an offload line to a `medium` or `high` prompt. With the pools down, or a dispatch that cannot start or fails,
  the work stays in the session.
- Owner default (2026-12-24): where Databricks is set up, `claude-code claude` on its own sign-in starts through the
  proxy and serves every Claude model Databricks has (the `sonnet`, `opus` and `haiku` aliases included) from
  Databricks first, the subscription last; a model Databricks lacks, such as Fable, stays on the subscription.
  `"subscription": {"offload": false}` in the routing overlay turns it off (`docs/reference/providers.md`, rule 9).
- Owner default (2026-12-24): a single tools task that names no runner, provider or profile goes through the opencode
  middle to a pi worker, so a coordinator watches for a timeout or a worker that dies, on the pool's Databricks models.
  `--model` runs one task straight on pi. With no usable middle the task runs on pi directly, then on the route as
  asked, with a `notice only` line; `plan run` orders follow the same chain. Never skip the middle to save tokens.
- Owner default (2026-12-17): prefer Claude models on that pool for most delegated work; use Sonnet for standard
  coding/debugging/review and the existing fast/deep tiers for smaller or harder work. Preserve explicit model
  choices and native runner compatibility; Pi and OpenCode can carry cross-family roles.
- In Antigravity host sessions, dispatch coding, review, and multi-file leaves via `claude-code gateway ultra-rotate` /
  `agents dispatch` (`google·agy` `claude_3p` + `--pool databricks` `pi`/`opencode`) instead of
  `invoke_subagent(TypeName: "self", Model: "inherit")`; pass `Model: "flash"` on native `research`/`browser` subagents
  ([ultra-orchestrator.md](../skills/subagent-workflows/references/ultra-orchestrator.md)).
- See what ran: `claude-code agents dashboard --tree --status running`; read a leaf: `agents wait|result|tail <id>`.
- **Agent tool labels:** the host already prints the agent type, so start `description` with the full served model id
  and a few words (`databricks-claude-sonnet-5-5: proxy cooldowns` or `claude-opus-5-5: route table`), never the agent
  name again or the whole task.
- Whether a finished edit is committed is the project's rule, so check it (`CLAUDE.md` → Working guidelines). A change
  you did not make is the owner's or a peer's: never revert or overwrite it. Stage named files only; no AI-attribution
  footer.
- Skills & CLI refs: `skills/subagent-workflows/SKILL.md` (fan-out, briefs, hand-backs; lanes in
  `skills/subagent-workflows/references/worktrees.md`), `skills/simplify/SKILL.md` (tighten a diff),
  `docs/reference/review.md` (`review run|audit`, `--benchmark`), and `claude-code clean --doc-sweep`
  (`CLAUDE_CODE_DOC_SWEEP=on`).

## Providers and routing

A request is a `route.Overlay` that `pick.Plan` turns into ordered hops; preview it with
`claude-code gateway resolve <agent> [--pool P] [--provider P] [--profile P] [--model M] [--tier T]`. Registry,
cooldowns, pools and the planner's steps: [docs/reference/providers.md](../docs/reference/providers.md).

- **Closed list & verified matrix:** a route exists only for a signed-in login and a served model (`claude-code
  gateway models`); Databricks routes come only from `ok` rows in `state/providers/reach.db` (`claude-code databricks
  check` or `claude-code gateway models --discover [--full] [--all]`). Three workspace profiles (`dev`, `qa`, `prod`)
  carry both `serving` (`databricks-*`) and `gateway` (`system.ai.*`, `/p/<profile>/g`) surfaces; `--provider
  ai-gateway` and `--pool ai-gateway` select `provider=databricks` + `surface=gateway`, and legacy `gw-*` rows in
  `reach.db` normalize automatically.
- **Workspace rotation & labels:** Databricks workspaces try their service principal (`m2m`) before their paired user
  sign-in (`oauth`) on the same workspace profile (`token/<login>:<auth>` in the vault cache); on WSL, where the
  user's own browser can renew the sign-in, the user sign-in leads and the service principal follows (owner,
  2026-12-24; the routing overlay's `principal` overrides either way). Multi-profile sessions share one proxy
  credential (`SessionClaims.Profiles`) and print `(<n> profiles)`.
- **Nothing is substituted:** an explicit model that is not served gives an empty plan with the nearest served ids.
- **Selectors replace the pin:** `--pool` or `--tier` drops the agent's pin;
  `--fallback none|pin|pool|agents|all` controls hops.
- **Model ids carry no route:** no `provider/` prefix, `:`, `@` or `·`; provider and profile are their own flags.
- **Defaults change by overlay:** `claude-code vault overlay --set providers|models|routing '<json>'`.
- Skills: `skills/dbx-expert/SKILL.md` (Databricks errors, profiles), `skills/magnitude/SKILL.md` (local models).
