---
when: dispatching agents, editing overlay keys, or authoring agent/command files
paths:
  - "internal/agent/**"
  - "internal/routing/agentconfig/**"
  - "internal/routing/agentid/**"
  - "internal/driver/**"
  - "internal/dev/setup/install*.go"
  - "agents/**"
  - "commands/**"
---
# Agents: dispatch, overlay, agent CLIs and authoring

What a session needs to dispatch an agent, change agent code, or write an agent or command file. Roster and
dispatch rules: `CLAUDE.md`. Briefs, relay, concurrency, escalation and test agents:
`skills/subagent-workflows/SKILL.md`. Verbs:
`skills/subagent-workflows/references/agent-verbs.md`; ask flags and lifecycle:
`skills/subagent-workflows/references/cost-routing.md`. Routes,
credentials and the proxy: `providers.md` and `credentials-proxy.md`. Pi and carried asks: `pi-carried.md`.

## Commands

- `claude-code agents sync [--agent a] [--dry-run|--check]` projects agents and instructions; install runs it.
- `agents list` shows CLI agents, not the subagent roster; JSON exposes capabilities.
- `agents tree [--jobs|--detail|--files]`: active sessions, dispatches, held/free dirty files, leaf notes;
  `agents dashboard` for live redraws. `agents watch [--once]`
  lists stale jobs and next actions; hooks run it; `--once --state` adds the state report.
- `agents label <type> [--profile p] [--model m] --task F` prints the resolved description prefix (aliases or full
  ids; Databricks labels use full ids). `review scope --range <r> --caps` checks scope.
- `agents ask --brief FILE|-|'{...}'`: task-only JSON (`prompt`, `own`, `report`, `verify`, `contract`, `action`);
  configuration goes in `--overlay`. An unknown key or bad value exits 2 naming the nearest key. `--batch` lines
  take the same keys plus `id` and `plan_task`. Go runs `verify` once after an answered run with status ok (not for
  remote work) and records it; a failed verify does not change the run's status.
- `agents ask --dry-run` prints agent, route (as `gateway resolve`), hops, overlay and the canonical argv through
  the real resolvers; no record, no model call, no pick stamped; not with `--live`, `--batch`, `--job`.
- `agents ask --overlay '{"agents":<json>}'` defines agents inline (`name`, `description`, `prompt`, `tools`,
  `model`, `max_turns`, `agent`, `profile`, `effort`); `host` with `agents` exits 2.
- `agents ask --loop "<goal>"` (top level only) plans rounds on `--loop-planner` (claude), runs them on the
  `--batch` pool, retries a failed part once on claude (not a typed model or `"fallback":"none"`), keeps state in
  `state/harness/ask/loops/<id>.json`; resume with `--loop-resume <id>`.
- Reviews: diffs go through `claude-code review loop` (ledgered, other family); `/code-review` is the in-session
  fresh-context pass; `claude-code <agent> review [--adversarial] [--base <b>]` is the unledgered primitive the loop
  calls.
- Cloud execution needs outermost overlay `{"cloud":true}` and the vendor login: `claude-code claude review
  [--base b|--pr]` runs ultrareview; `claude-code codex cloud exec "<q>" --env <id>` submits. Cloud
  status/list/diff/apply need no opt-in. Vendor passthrough refuses ultrareview/cloud exec; use the harness lane.
- `<agent> models` passes through to the vendor CLI; the catalog is `<agent> catalog`. For codex and copilot,
  `databricks -p dev` (or `--profile dev`) selects the profile; everything after the first `--` goes to the vendor
  CLI untouched (`claude-code copilot -- databricks`).

## Dispatch behavior

- R30: tools run whole and unprompted, Claude under `bypassPermissions`; `--workdir` is not a write boundary.
- Tools default on. Overlay `tools: false` disables them for claude, opencode and pi; copilot's SDK rejects calls,
  gemini receives an instruction only, codex keeps a read-only shell. `noTools` is Claude-only. An allow rule never
  reopens a deny.
- `ask --format json` envelope: `agent`, `status` (`ok|error|partial|quota|stalled`), `model` (what ran),
  `invoked_model` (what was asked), `answer`, `usage`, `duration_ms`, `fallback*`, `handoff`, `transport`,
  `route`/`requested_route` objects. Isolation: overlay `noPersist` (claude, codex), `debugFile` (claude, gemini).
- `ask --retry <id>` of a run cut off by a deadline, stall, idle or auth-retry runs on claude unless an overlay
  `model`, `agent` or `"fallback":"none"` pins the route or claude itself was cut off; it names the move. A plain
  resubmit of the same agent, model and task within 60 minutes gets the same rule
  (`state/harness/agent/cutoffs.json`, task hashes only); a successful run on the route clears its entry.
- **Caps:** nesting depth 5, live children per parent 8, tokens under the root 20,000,000 (`0` = no cap for that
  source; invalid uses the default). Without an explicit bound use the default; with env
  (`HARNESS_DISPATCH_MAX_DEPTH`, `_MAX_CHILDREN`, `_MAX_TREE_TOKENS`) and overlay (`maxDepth`, `maxChildren`,
  `maxTreeTokens`) bounds use the tighter positive limit (zero does not erase the other source's positive cap). Caps
  propagate to descendants, apply to nested dispatches only and refuse terminally; a running dispatch is never stopped.
  With no dispatch id in its env, a dispatch finds its parent by walking its parent processes (macOS and Linux), so
  `env -i` in a leaf does not make a top-level dispatch; the route fence is not restored that way. A live top-level
  `--carry` level is not counted.
- **Memory jobs:** `memory update` (`--dream`) and catch-up run claude on their prompt only, with tools, each hop at
  `"fallback":"none"`: the pin, the other Databricks workspaces, then `magnitude`/`local` when its `/models` answers
  within 2 s (marked lower trust).
- Agents propose memory in reports; the main session writes it. Dispatch attaches recall pointers.

## Overlay

`agents ask --overlay`, `gateway --overlay` or vault env `COWORKER_OVERLAY` take one flat JSON document: schema 2
(omitted/older accepted), a private regular file ≤64 KiB, inline JSON or `-`. A typed unknown key stops with a
named-key error; a stored unknown key warns and is dropped; invalid values stop, except malformed optional caps,
which use defaults. File ownership, env-name refusals, relaunch and `--env`:
`skills/subagent-workflows/references/dispatch-policy-details.md` → Overlay; `outputSchema`:
`skills/subagent-workflows/references/prompts.md` → Handoff contract details.

- **Source:** ask uses `--overlay`, else the run's `COWORKER_OVERLAY`, else the vault default (top level only);
  the three are never merged. A typed flag overrides an inherited or stored key; settings sit below.
- **Flags and keys are one setting:** every launch and `ask` flag with an overlay key (`--profile`/`--provider`,
  `--model`, `--direct` → `endpoint`, `--keep-env` → `keep`, …) is accepted either way. Both with the same value are
  one setting; with different values the command exits 2 naming the flag. Actions (`--print-env`, `-h`) stay flags.
- **Route unit:** an explicit route names provider and profile together and endpoint travels with it; a partial
  unit is refused (a provider without profiles may be selected alone by flag). The pool pick is overlay profile
  `auto`; `ask --profile auto` and `label` refuse it. A batch-wide flag must agree with a line's overlay.
- **Model routes:** vault overlay `providers` → `routing.modelRoutes` (`providers.Routing`, not a dispatch key; an
  overlay's set map replaces the whole) maps a model alias or Claude id to ordered `provider:profile` rows (`auto` =
  any profile), e.g. `opus: ["databricks:auto","anthropic:auto"]`. `routing.pool` sets the default tier pool (`claude`,
  `native`, `hybrid`, `auto`; default `claude`), overridable per call via `--pool` or overlay `pool`. `agent.TierPool`
  and `PickTierSlot` (used by `rotateTierPool` on untyped pool and external-agent dispatches) expand those rows
  dynamically across every ready non-`last_resort` profile, skipping held or unserved models, and rotate slots by live
  inflight load then shared per-tier LRU (`providers.md` → Tier classifier order). `agent.ResolveTier` resolves a single
  agent's first ready row.
- **Children:** a dispatch derives a copy of the parent's overlay plus the call's input (`Overlay.Derive`) and never
  writes back. Children take only the table's inherited keys, then their own; shell model variables and kept
  credentials do not cross. A dispatch child is fenced to the leaf's concrete profile within the inherited fence
  (`auto` and session children add none); a closed fence fixes provider and allowed profiles, not endpoint or
  identity. Fallback clears the model when provider/profile changes without an explicit model.
- **Replay:** session state saves route, model, inherited caps, runner and fence (`--resume` → `HopResume`, the
  saved overlay whole, overridden only by typed keys). Job records save route, model, fallback, caps and budgets
  (`--retry`/`--job` → `Record.ReplayOverlay`). Append/resume may replace run restrictions and budgets, never widen
  caps or the fence.
- **Interactive launch:** needs explicit `--overlay`; it skips keys only `ask`/`gateway` use (`fallback`, `cloud`,
  budgets, `tokenCommand`, `codexNetwork`) with a note when typed; the fence still binds at token mint.

The table is the only overlay key catalogue. Schema `both` = accepted for launch and dispatch, `dispatch` = launch
drops the key and warns when explicitly supplied (not enforced at launch), `none` = rejects presence. Child =
inherited by a child (`reset` regenerates). Tighten: `yes` cannot loosen, `fenced` follows the inherited fence,
`if set` caps an explicit value. Acceptance does not promise consumer support.

| Key | Type | Schema | Child | Tighten |
| --- | --- | --- | --- | --- |
| `schema` | `int` | both | reset | no |
| `provider`, `profile` | `string` | both | yes | fenced |
| `identity` | `string` (`user`) | both | yes | no |
| `account`, `endpoint` | `string` | both | yes | no |
| `model`, `effort` | `string` | both | no | no |
| `fallback` | `string` | dispatch | yes | no |
| `runner` | `string` | both | yes | no |
| `host`, `remote` | `string` | both | no | no |
| `providerMode`, `set` | `map[string]string` | both | no | no |
| `unset`, `keep` | `[]string` | both | no | no |
| `tokenCommand` | `*[]string` | dispatch | no | no |
| `maxChildren`, `maxTreeTokens`, `maxDepth` | `*int` | both | yes | yes |
| `codemode` | `string` | both | yes | no |
| `fence` | `*route.Fence` | both | yes | yes |
| `budgetUSD` | `*float64` | dispatch | no | if set |
| `budgetCredits` | `*int` | dispatch | no | if set |
| `codexNetwork`, `cloud` | `bool` | dispatch | no | no |
| `noTools`, `noPersist` | `*bool` | both | true only | yes |
| `tools` | `*bool` | both | false only | yes |
| `timeout` | `string` | both | yes | yes |
| `agent`, `pool`, `tier` | `string` | both | no | no |
| `agents` | `json.RawMessage` | both | no | no |
| `systemPrompt`, `appendSystemPrompt` | `string` | both | no | no |
| `outputSchema`, `debugFile`, `googleTools` | `string` | both | no | no |
| `native`, `autonomous`, `fleet`, `enableMemory` | `*bool` | both | no | no |
| `file` | `string` | both | no | no |
| `files` | `json.RawMessage` | none | no | no |

Caps take the smaller positive value. Budgets stay unset unless supplied, then cannot exceed the parent's: USD is
Claude-only (>0), credits Copilot-only (integer ≥30). `timeout` (R12; a positive Go duration) only shortens.
Top-level `codexNetwork` enables network in `workspace-write`; `cloud` uses vendor cloud with its own login. `file`
is launch-config only.

- **No Anthropic account for external agents** (owner, 2026-11-30): codex, copilot, gemini, opencode and pi never
  use the `anthropic` rows, `ANTHROPIC_API_KEY`/`ANTHROPIC_KEY` or a claude.ai login. Overlay and pins refuse them,
  ladders skip the rows, child env drops the keys even under `HARNESS_KEEP_ENV`, the advisor refuses them
  (`agent.Serves`, `ask.canUse`, `proc.ScrubAgentCredentials`).

## Model precedence

See `skills/subagent-workflows/references/agent-runtime.md` → Model precedence.

## Slash commands

See `skills/subagent-workflows/references/agent-runtime.md` → Slash commands.

## Messages

See `skills/subagent-workflows/references/agent-runtime.md` → Messages.

## Proxy routes

See `skills/subagent-workflows/references/agent-runtime.md` → Proxy routes.

## Config writes and parity

See `skills/subagent-workflows/references/agent-runtime.md` → Config writes and parity.

## Authoring: agent, command, skill or brief

- Agent = reusable role; skill = method; brief = task. A one-off role is a Claude brief, never a file. Split for
  different expertise, tools, authority or reused shapes; merge wording-only variants. A routing-only role is a
  direct carried ask (Pi plain), except the four external workers; saved stages use Claude.
- `agents/<name>.md`: flat, one definition, frontmatter `name` equals the file stem, or rendered from a source
  (`change-protocol.md` → Prompt sources); the description says when to use it. Sections as needed: Role,
  Invocation, Owns, Knows, Verbs, Hands off to, Procedure, Report contract, Don't.
  Knows lists references and when to read them; nothing loads upfront. List only needed tools.
- `commands/<name>.md`: a short launcher that reads `$ARGUMENTS`, runs the agent or script and relays the report.
  Procedures go in agents or skills, skill shell in `skills/<name>/scripts/`, other logic in Go verbs or Make.
- Skills start from `docs/templates/skill.md`: one procedure home, heavy material in references.
- Models: name an alias (`providers.md` → Model selection). Leaves default to sonnet; an unpinned Claude leaf uses
  the tier model (haiku/sonnet/opus); Plan inherits; relay types use haiku. Raise one call with the Agent `model`
  parameter. File `inherit` means the session model with no hook pin; a call's `model:inherit` is unset.
  Frontmatter also takes effort, maxTurns, isolation:worktree, background, memory; check unknowns with
  `claude --debug`.
- A new CLI is registered in `internal/routing/agentid/agentid.go` plus its vendor `agent.Register` row; subagent
  types live in `agents/`. Prose instructs, hooks enforce: `skills/subagent-workflows/references/patterns.md`.
- Use adaptive thinking, never manual budgets. Cache stable large prefixes with `cache_control`; keep per-call text
  out of them.
