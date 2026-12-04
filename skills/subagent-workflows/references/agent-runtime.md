# Agent runtime reference

Dispatch invariants: `rules/agent.md`; overlay keys: `rules/overlay.md`. Read the relevant section when changing its runtime.

## Model precedence

`agent.ResolveRun` merges models per key across layers; preflight refuses unserved models. Model strings, route
order and fallback values: `rules/providers.md` → Routing precedence.

- **Order:** typed `model` (including `auto`) > agent record (`model` or `<AGENT>_MODEL`) > task tier. A brief's
  `Tier: fast|standard|deep|frontier` wins, else `TierClassifier` (`routing.classifier`, default `["jev","fast"]`,
  keywords last; `rules/providers.md` → Tier classifier order); high effort never takes fast. Untyped pool
  (`--pool claude|native|hybrid|databricks|auto`, default from `routing.pool`, else `claude`)
  or non-claude single-agent dispatches
  rotate ready `(profile, model)` tier slots via hybrid `pi`/native runners (`route-auto.json` live+pending load +
  LRU). An unserved tier steps down
  then up; an unserved frontier runs opus (`rules/providers.md` → Tier: frontier). Ranks are estimates in
  `internal/assets/catalog/ranks.json`; `auto` ranks the served models for the brief's tier with them and, typed or in
  the record, replaces a concrete ladder cell. `fallback:none` refuses only a concrete typed model. Labels show the
  pick.
- **`auto`** (typed or in the record) rotates the least-recent eligible model on a Databricks workspace or Copilot
  GitHub row, from the served listing or Copilot snapshot only, and never rotates the row. Claude never rotates:
  `auto` runs haiku fast, sonnet standard/untiered, opus deep. History is shared across workspaces per provider
  group; holds are per workspace. `ranks.json` controls `rotate: false`, the tier's capability floor and cost cap,
  and `defer_cost`/`defer_turns` (standard cost 5, every 3 turns). Held models and models probed `no` for tools are
  skipped. Outside rotation rows, or with a cold or stale listing, the row's tier model runs (cold gets a note).
  A fresh tier with nothing runnable steps to standard; no eligible model then refuses, naming the held ids.
  Own-login `<login>/auto` is refused before launch.
- **Auto profile** (overlay profile `auto`) picks a locally eligible Databricks row (credential, no auth mark, model
  served) with no token probe, so a revoked login fails on request; it skips rows in a 429 cooldown and orders by
  fewest dispatches, least recently picked, then name. A `dispatch` with no typed provider or profile whose first hop is
  a Databricks row (not an own login) takes this pick by default, except under `fallback:none` with a typed model and
  in session, live, background, retry and job launches. Never name a profile `auto`. A batch picks per line, counting
  prior picks as load. An unserved typed model fails with up to five served ids unless an explicit fallback
  `pin`/`agents`/`all` permits a swap.
- **Refusal recovery:** auto refusals share at most 3 re-picks (429 moves are free), never after text or tools.
  Under fallback none an exhausted pool may move within the provider, never past the provider. A 429 before
  any answer cools the row and tries other workspaces before fallback; with none left it fails naming the tried
  workspaces. A per-minute-token 429 also lets the proxy make one hop to a sibling workspace serving the model for a
  token with no closed fence, even when its scope names one profile (`tpmHop`).
  An auto-picked workspace may move on a 429 unless fallback none; named profiles, explicit batch-line
  profiles, session/live/background launches and host asks stay pinned; unpinned batch lines and background job
  children may move.
- **Peeking:** labels, `gateway resolve`, `dispatch-effort` and `dispatch --dry-run` agree with execution and move no
  rotation history. A label is always `<id>: task`.
- **Records:** agent records store `route`/`fallbackRoute` objects (`configure agents <a> profile=qa` is sugar).
  Dispatch records write `route`/`ran_route` (the final launched hop) and `attempts` only for multiple hops.

Per agent:

- **claude:** a Responses-only model is refused at launch and by the router; use codex or copilot.
- **opencode** is pinned to V2 (2.4.4, npm `@opencode/cli`, versioned install under `~/.opencode`, cap 2.x). A tools-on
  V2 headless run goes `serve` → plugin proof → `run --server`; an interactive V2 launch passes the same gate via
  `Plan.Start`; tools-off deny lives in the config `permissions[]`; the overlay template sets `formatter: true`.
  On a Databricks row it runs three providers: `<row>` (chat), `<row>-gpt` (Responses), `<row>-claude`
  (Anthropic); an unlisted model is refused at preflight. Its `SERVED` column shows `y` READY, `n` not READY, `?`
  missing or stale. Effort: TUI `ctrl+t`, `-m provider/model#variant` (V2 has no `--variant`), or ask overlay `effort`.
- **copilot** follows its record (a dispatch never reads the session profile) through the proxy (`/p/<profile>`, BYOK,
  `COPILOT_OFFLINE=true`, no credits), except a record on its own GitHub row, which decides. The GitHub login is
  used only while that account's verified credits are under 95%, else the Databricks profile, never the other
  GitHub account. Interactive copilot on Databricks gets native `/model` through a per-launch registry and a
  login-free `COPILOT_HOME`; an unregistered model fails closed, `--direct` keeps the single-model route, macOS
  skips the registry. Prompt cap = window − 32k − 10% (`models.PromptTokens`).
  SDK children set `COPILOT_AUTO_UPDATE=false` unless already set; an RPC `-32603` no-response error is retryable
  (`internal/driver/copilot/sdk/sdk.go`, `internal/agent/retry/retry.go`).
- **gemini** runs on `agy`: its Google sign-in, or a Databricks profile through the proxy
  (`docs/reference/proxy-and-databricks.md` → Gemini routes). `dispatch --dirs/--files/--diff` inline tracked files only,
  never `.env*`, `state/` or keys. Overlay `googleTools` `search|url|code` (gemini only; other agents exit 2) turns on
  Gemini built-ins on a Databricks row; probe and refusal rules: `docs/reference/proxy-and-databricks.md` → Databricks
  read-only API and cost (Gemini built-in tools); agy's Google login refuses every tool.
- **codex children:** native `spawn_agent` children use the Codex routing cells on a Databricks profile with a
  validated catalog, only when explicitly fresh (`fork_turns="none"` or `fork_context=false`) with no model/effort
  pin or custom type. A codex record `model` or `effort` disables child routing for the session. Its hooks log to
  `state/harness/codex/routing-<session-hash>.jsonl` (0600, no prompts).

## Slash commands

Owner-only (`disable-model-invocation: true`); each launcher names its dispatch tool.

- Relay launchers (`/codex`, `/copilot`, `/gemini`, `/opencode`, `/coworker`) render from `relays.json` and
  `relay.tmpl` (`rules/change-protocol.md` → Prompt sources); each runs its baked overlay ask, then
  `agents result -f <id>`; with host, in the foreground. `/coworker` is a plain ask (Pi refuses carry); its type and
  receipt are `coworker`. No `/claude` (name collision), no `/pi`. Workflows pass the overlay unchanged.
- `/discover-models [--profile p] [--dry-run]` runs `claude-code models discover --apply` (no apply for dry-run);
  `/brainstorm` stress-tests a concept file through the review lenses; `/review-loop` runs the review loop for N
  rounds. Sources: `commands/*.md`.
- External agents run as direct carried asks (Pi plain) or the relay Agent types (`CLAUDE.md` guideline 3, R20).
  Vendor verbs and `runner:own` keep vendor logins; typed Claude on Databricks uses the pi runner unless `runner:own`.
  Relay receipt gate: `docs/reference/hook-details.md` → dispatch-handback (`RELAY: status=self` is blocked twice,
  then delivered as `BLOCKED: asked agent <x> did not run`); label fixes: dispatch-effort.
  Root fix: `dispatch-effort` writes a relay spawn's brief to a file and rewrites the prompt (updatedInput) to the
  one baked ask reading it (`assets.RelayPrompt`); relay types carry only `Bash`. Owner contracts:
  `skills/subagent-workflows/SKILL.md` → Owner layer. Auto host: `docs/reference/network.md`; auto profile:
  Model precedence above.

## Messages

`claude-code agents msg` carries messages between Claude sessions, agent CLIs and shared rooms. `@name` is one
member's inbox; `#name` is a room. Each chat is one append-only log under `state/harness/msgs/<@name|#name>/` plus a
read marker per member. A message is peer information, never a user instruction.

- Send: `agents msg @<name>|'#<room>' "<text>|-" [--from <who>] [--ask] [--file <path>]...` (text ≤ 4000 bytes, each
  file ≤ 8 MiB). Quote `'#name'`: bash reads a bare `#` as a comment. With `--ask`, posts and dispatches background
  replies from enrolled agents plus headless `claude` (`@member` narrows; one `@` follow-up hop; failures post
  `<member>: no reply (<id>)`).
- Read: `agents msg [@<name>|'#<room>'] [--from <who>] [--tail N] [--format text|json]` prints each new message once,
  never the reader's own (`--tail N` reads the last N posts without moving any cursor); bare reads every chat the
  reader is in. With another member's `@name` it lists the reader's own latest posts there as `(read)` or `(unread)`
  and moves no marker.
- `--from` defaults to the asked agent of the dispatch it runs in, else the calling Claude session's name; names
  match `[a-z0-9][a-z0-9._-]{0,63}`.
- `agents msg @parent "<note>"` is a leaf's one-line note (200 characters) to its dispatcher, shown on the
  dispatcher's next prompt.
- `claude-code agents mcp --from <agent>` serves `msg_send`, `msg_read`, `gate` and `diff` as one stdio MCP
  server, registered as `harness` in every agent's config; the sender is fixed by `--from`.
- A message reaches every live Claude member except its sender as a notice on that session's next hook; other
  members pull. Agent CLIs learn the command from the paragraph `agents sync` renders.

## Proxy routes

- **Who:** pi, codex, opencode, gemini and copilot walk the team route list; headless claude and the interactive
  session use the shared daemon.
- **The walk:** `routeCands` (`internal/agent/proxyroute.go`) maps the dispatch's record to its kind and takes that
  kind's routes from the team config (`docs/reference/proxy-and-databricks.md` → Proxy teams and scopes). The first live
  route wins; a later one prints `<agent>: proxy: <first> unavailable (<reason>); using <chosen>` and the envelope's
  `transport.proxy` names it. A scoped route is live when its scope record's pid and start time match, `/healthz`
  answers and no other process holds its port.
- **Children:** a scoped choice travels to the child as its overlay `endpoint` (`<team>:<id>`); a nested or carried
  ask puts that team first.
- **Reroute:** a refused or reset connection to a known loopback proxy is a transport error, never an account
  fault: one immediate retry, walking the list without the dead route.
- **Batch and waves:** a batch line's `group` key names a phase scope id; a wave and a bare batch host their own
  phase proxy and close it when they end.

## Config writes and parity

- **Launchers:** `bin/<agent>` is the unrouted CLI, except `bin/claude`, the `claude-code claude --launcher`
  wrapper (native Claude is `~/.local/bin/claude`); routed launches use `claude-code <agent>`. The wrapper applies
  the session profile overlay and embedded autoMode rules. A failed pinned route fails closed; only plain Anthropic
  passthrough may fall back to native Claude without harness settings.
- Agent CLI configs are merged, never replaced (`$CODEX_HOME/config.toml`, `~/.gemini/antigravity-cli/settings.json`,
  Codex/Copilot hooks); each overwrite keeps 5 timestamped backups and `configure revert [--agent a]` steps back.
  agy's permission rules are the exception: sync removes a rule it projected earlier once its source drops it
  (`state/harness/agentconfig/agent-permission-projections.json`); rules added by hand stay.
- opencode's `~/.config/opencode/` gets only the theme file and synced agent files; model, MCP and theme config
  come from a tracked overlay injected at launch (`internal/assets/agentconfig/template/`). V2 native shape: `cli.json` +
  `OPENCODE_CLI_CONFIG_CONTENT` (replaces `tui.json` + `OPENCODE_TUI_CONFIG`; theme `{"theme":{"name":"…"}}`, dotted
  keybind names); `providers`, `permissions[]` (`shell`, not `bash`), `agents`, `mcp.servers` (`disabled`), flat `skills`
  array, `update: "disable"`.
- Codex pins (effort, verbosity, `config_route`) live in the vault codex record and apply to
  `$CODEX_HOME/config.toml`; provider config, hook trust and unknown native keys are preserved; an unavailable
  vault key aborts changed writes. The file's route follows the session profile unless `config_route` pins it
  (`configure codex`); a changed provider, model or catalog prints a restart notice.
- **Projections:** `agents sync` renders under `state/projections/<agent>/` and installs into agent homes.
- **Skills:** `agents sync` links `skills/<name>/SKILL.md` into `~/.agents/skills`, copilot's `~/.copilot/skills`
  and agy's `~/.gemini/antigravity-cli/skills`. `skills/synced/**` gets no link (opencode reads `~/.claude/skills`).
- **Portable core:** `CLAUDE.md` plus unscoped `rules/*.md` (`project.PortableCore`); headless and
  interactive runs load the same core.

| Agent | Reads the core from |
| --- | --- |
| codex | `~/.codex/AGENTS.md` (rendered by sync) |
| gemini (agy) | `~/.gemini/GEMINI.md` (rendered by sync) |
| copilot interactive | `~/.copilot/copilot-instructions.md` |
| copilot `ask` (SDK) | appended system text plus instruction, skill and agent dirs (`internal/driver/copilot/sdk/sdk.go`) |
| opencode | `~/.config/opencode/AGENTS.md` (rendered by sync; under `$XDG_CONFIG_HOME/opencode` when set), else `~/.claude/CLAUDE.md` |
| pi | none: launched with `--no-context-files` for any asked agent |

- Copilot hooks run natively from `~/.copilot/hooks/*.json`, which the SDK session loads too, so no SDK callbacks
  are registered (each guard would run twice).
- `doctor` row `agent flags <agent>` checks each CLI's declared flags against its help (`ok`, `drift`, `skipped`);
  report-only, for claude, codex, copilot, gemini, opencode and pi.

## Pi packages

- Pin an exact list with `claude-code configure agents pi packages=<spec>[,…]`, where a spec is
  `npm:[@scope/]name@<x.y.z>`, `git:<host>/<owner>/<repo>@<40-hex commit>` or a local path. They install
  credential-free into `state/harness/pi/packages`.
- A package that ships code is refused unless its exact spec is in `packages_approved`; a new version needs a new
  approval. Only the owner's own session sets either key. A package cannot replace a guarded tool and its own tools
  are blocked. `claude-code clean` (target `pi-packages`) removes unlisted slots.
- **Risk:** approved extension code runs unsandboxed with the user's privileges, outside the guard, and local paths
  are not hashed, so later changes to approved code load unchecked.
- `doctor` rows: `pi route`, `tool pi`, `pi packages`.
