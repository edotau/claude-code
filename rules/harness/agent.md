---
when: dispatching agents, working on Pi runner or carried asks, editing overlay keys, or authoring agent/command files
paths:
  - "internal/agent/**"
  - "internal/routing/agentconfig/**"
  - "internal/routing/agentid/**"
  - "internal/driver/**"
  - "internal/assets/pi/**"
  - "internal/dev/setup/install*.go"
  - "agents/**"
  - "commands/**"
---
# Agents: runner, dispatch, overlay and authoring

Client-runner wrap (Pi and carried asks), dispatch contracts, the overlay key catalogue and authoring rules.
Roster and dispatch rules: `CLAUDE.md`. Workflows and operational playbooks live in skills:
`skills/subagent-workflows/SKILL.md` (verbs/flags: `references/agent-verbs.md`; fallback/lifecycle:
`references/cost-routing.md`; model precedence, slash commands, messages, proxy routes, config parity, Pi packages:
`references/agent-runtime.md`; overlay env/relaunch policy: `references/dispatch-policy-details.md`).
Routes, credentials and the proxy: `providers.md` and `credentials-proxy.md`.

## Client runner (Pi and carried asks)

### Pi

Pi (`@earendil-works/pi-coding-agent`, pinned 1.6.0, Node 22.19+) is the client runner that wraps Databricks asks
through the proxy with no login of its own (`agents ask --overlay '{"agent":"pi"}'`; default leaf per R20, write
work included; `make` and live checks stay with the main session).

- **Runner hops:** a roster agent's first hop on its own Databricks route is Pi with that agent's resolved model,
  then its own CLI (`internal/agent/pirunner.go`, `piRunnerHops`). `runner: cli`, model `auto`, resumed sessions,
  `native: true`, `--carry`, `host`, `--user`, a vendor session or budget, and `endpoint: direct` keep the own CLI.
  Plain `agent: pi` tries Pi on the workspace, sibling workspaces with the same model, then Claude; leaving Databricks
  needs typed `fallback: all`. Own-login routes (Anthropic, Copilot, Google) stay unchanged.
- **Isolation & guard:** private state dir (nothing in `~/.pi`); `--no-context-files --no-mcp --no-approve
  --no-extensions --no-skills --no-prompt-templates --no-themes`, so a Pi brief must stand alone. Tools (`read`,
  `bash`, `edit`, `write`, `grep`, `find`, `ls`) run through the guard extension calling `hook PreToolUse --pi-guard`
  (`rules/harness/hooks.md` → Pi · plugin); missing guard or wrong version fails closed. Pi has no sandbox and does
  not inherit hook overrides. The guard also registers typed `gate` and `handback` tools
  (`skills/subagent-workflows/references/prompts.md` → Handoff contract details).
  Overlay `set` naming Pi's agent dir or a harness-owned name is refused. Only menu ids run or enter `auto`.
- **Success & wires:** exit code proves nothing — require `agent_settled`, last stop reason `stop` and no open tool
  call. Wires (`internal/driver/pi/config.go`, `pickWire`): Claude → Anthropic; Responses-capable non-Claude, non-Grok
  → Responses; rest → chat. `effort` maps to `--thinking`; `"endpoint":"direct"` is refused; no interactive launch.
- **rtk & code mode:** rtk shims (`state/harness/rtkwrap/bin`, logged to `decisions.jsonl`; none on Windows) wrap
  piped tool commands except in code mode (`rules/standards/rtk.md` → Code mode). Pi loads `builtin:codemode` (`only`
  routes every tool through scripts); `"agent":"coworker"` is `"agent":"pi","codemode":"on"`.
- **Local last hop:** after hosted hops fail before answering, one `magnitude`/`local` hop may run
  (`internal/agent/localhop.go`, `ranks.json` `local.stage: last`, fast/standard only). Barred by `fallback: none`,
  typed model, `native`/`host`/`--user`, fence, security briefs or prompt over `local.max_prompt`. Fable on
  Databricks is refused, never replaced by Opus.
- **Packages & doctor:** `skills/subagent-workflows/references/agent-runtime.md` → Pi packages (`pi route`, `tool pi`,
  `pi packages`).

### Carried asks

`agents ask --carry --overlay '{"agent":"<a>"}' [ask flags] -- "<task>"` runs the inner ask with identical task bytes
and streams its output, with no model call of its own on success.

- Only `codex`, `copilot`, `gemini` and `opencode` carry. Refused: `pi`, `claude`, personas, `--live`, `--batch`,
  `--loop`, `--loop-resume`, `--waves`, `--retry`, overlay `host`, `--dry-run`, `--env`, `--overlay -`.
- Cutoff (deadline, stall, idle, auth-retry) hands the task and last 16 KiB of output to Pi (`takeover_of`, receipt
  `ask: finished by pi (<model>)`); a typed model plus `fallback: none` refuses takeover.
- Long runs: `--background`, then `agents result -f <id>`; `--events` streams child and takeover events.
- Carried children have direct-call depth, inherit caps and carrier's fence, add no route (name the route explicitly),
  and exclude Pi's rtk shims from PATH.

## Dispatch behavior

Commands and flags: `skills/subagent-workflows/references/agent-verbs.md` (`agents sync|list|tree|dashboard|watch|
label|ask`, `<agent> models|catalog`). Reviews: diffs go through ledgered `claude-code review loop` (other family;
`/code-review` is the in-session fresh-context pass; `<agent> review` is the unledgered primitive the loop calls).
Cloud execution (`claude review` ultrareview, `codex cloud exec`) needs outermost overlay `{"cloud":true}` and the
vendor login; status/list/diff/apply need no opt-in.

- **Tools (R30):** default on, unprompted (`bypassPermissions` on Claude); `--workdir` is not a write boundary.
  Overlay `tools: false` disables them for claude, opencode and pi; copilot's SDK rejects calls, gemini gets an
  instruction only, codex keeps a read-only shell (`noTools` is Claude-only). An allow rule never reopens a deny.
- **Envelope & cutoffs:** `ask --format json` returns `agent`, `status` (`ok|error|partial|quota|stalled`), `model`,
  `invoked_model`, `answer`, `usage`, `duration_ms`, `fallback*`, `handoff`, `transport`, `route`/`requested_route`.
  Isolation: `noPersist` (claude, codex), `debugFile` (claude, gemini). `ask --retry <id>` (or plain resubmit of the
  same agent, model and task within 60 min; `state/harness/agent/cutoffs.json`) moves a cut-off run to claude unless
  an explicit `model`, `agent` or `fallback: none` pins it or claude itself was cut off.
- **Caps (nested dispatches only; refuse terminally):** nesting depth 5, live children per parent 8, root tree tokens
  20,000,000 (`0` = uncapped for that source; tighter positive bound between env `HARNESS_DISPATCH_MAX_*` and overlay
  `max*` wins; propagates to descendants). Parent process walking recovers ancestry if env is stripped (`env -i`),
  without restoring the route fence; a live top-level `--carry` level is not counted.
- **Memory jobs:** `memory update` (`--dream`) and catch-up run claude with tools at `fallback: none` per hop: pin,
  other Databricks workspaces, then `magnitude`/`local` (2 s `/models` check, marked lower trust). Agents propose
  memory in reports; main writes it.

## Overlay

`agents ask --overlay`, `gateway --overlay` or vault `COWORKER_OVERLAY` take one flat schema-2 JSON document (private
regular file ≤64 KiB, inline JSON or `-`). Typed unknown keys stop with a named-key error; stored unknown keys warn
and drop; invalid values stop except malformed optional caps, which use defaults. Source precedence (never merged):
`--overlay` > run `COWORKER_OVERLAY` > vault default (top level only); typed flags override inherited/stored keys, and
a typed flag differing from an explicit `--overlay` value conflicts (exit 2). Route unit: explicit `provider` and
`profile` travel together with `endpoint` (pool pick is overlay `profile: auto`; `ask --profile auto` and `label`
refuse it; a provider without profiles may be selected alone by flag). `providers` vault overlay `routing.modelRoutes`
(replaces the whole map) + `routing.pool` (`claude`, `native`, `hybrid`, `databricks`, `auto`) drive `agent.TierPool` /
`PickTierSlot` / `ResolveTier` (`providers.md` → Tier classifier order). Children derive by copy (`Overlay.Derive`),
inherit only `Child: yes` keys, and fence within the inherited fence to the leaf's concrete profile (auto and session
children add none). Env/relaunch/replay rules: `skills/subagent-workflows/references/dispatch-policy-details.md` →
Overlay; `outputSchema`: `skills/subagent-workflows/references/prompts.md` → Handoff contract details.

The table is the only overlay key catalogue (R36). `Schema`: `both` = launch + dispatch, `dispatch` = launch drops the
key (warning only when explicitly supplied; inherited keys drop silently), `none` = rejected. `Child`: inherited
(`reset` regenerates). `Tighten`: `yes` cannot loosen, `fenced` follows inherited fence, `if set` caps explicit value.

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

Caps take the smaller positive value; `timeout` (R12) only shortens; `budgetUSD` is Claude-only (>0), `budgetCredits`
Copilot-only (≥30); `file` is launch-config only. External agents never use Anthropic accounts or keys:
`credentials-proxy.md` → Credentials.

## Authoring: agent, command, skill or brief

- **Role vs method vs task:** agent = reusable role (`agents/<name>.md`, flat, `name:` equals stem, or rendered via
  `change-protocol.md` → Prompt sources; a one-off role is a Claude brief, never a file); skill = method
  (`docs/templates/skill.md`); brief = task; command = thin launcher (`commands/<name>.md`). List only needed tools;
  `Knows` links references instead of loading upfront.
- **Models & CLI registration:** name an alias (`providers.md` → Model selection); leaves default to sonnet (an
  unpinned Claude leaf uses its tier model: haiku/sonnet/opus), `Plan` inherits, relays use haiku. Register new CLIs
  in `internal/routing/agentid/agentid.go` plus vendor `agent.Register`. Prose instructs, hooks enforce:
  `skills/subagent-workflows/references/patterns.md`. Use adaptive thinking (no manual budgets) and keep per-call text
  out of `cache_control` prefixes.
