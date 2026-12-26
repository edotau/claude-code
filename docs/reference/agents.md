---
scope: harness
---

# Agents Reference: Runners, Drivers and Dispatch

The driver contract, runners, abilities, the dispatch record, mods and every `agents` flag. What an agent needs day
to day is the rule: [rules/agents-providers.md](../../rules/agents-providers.md).

How the harness starts work on a vendor CLI. Design: `plans/claude-code/archive/2026-12-04-schema-drivers-runtime.md`.

## Vocabulary

- **Agent:** one of five vendor CLIs, `claude`, `codex`, `copilot`, `gemini`, `opencode` (`route.AgentID`).
- **Runner:** how an agent is executed: `cli`, `pi`, `serve`, `sdk`, `http` (`route.Runner`; `auto` is request-only).
- **`pi` is a runner, never an agent.** A Pi driver is built for one agent and reports that agent.
- `coworker` is a pooled worker process (`servers.KindCoworker`), never an agent, runner or driver.
- `agents/*.md` is the subagent roster: `claude.md` is the general-purpose in-context worker, `Plan.md` and `Explore.md`
  override the host's built-in `Plan` and `Explore` agents, and `codex.md`, `copilot.md`, `gemini.md`, `opencode.md` are
  thin vendor wrappers. In-context agents use `disallowedTools:` rather than an exclusive `tools:` allowlist so they
  inherit MCP tools, `Skill`, `ToolSearch`, and `TodoWrite`. Each thin wrapper keeps `tools: [Bash]`, `model: haiku`,
  and `omitClaudeMd: true` because it only runs the forwarding `Bash` turn.
- **Cross-agent sync (`claude-code agents sync`):** projects `~/.claude` in Go (`internal/ops/install/sync_agents.go`,
  using `internal/tools/vendorcfg`) across global instructions (`~/.gemini/config/GEMINI.md`, `~/.codex/AGENTS.md`,
  `~/.config/opencode/AGENTS.md`, `~/.copilot/copilot-instructions.md`, `~/.pi/agent/AGENTS.md`), skills
  (`~/.agents/skills/*` and `~/.gemini/config/skills.json`), Antigravity scoped rules
  (`~/.gemini/config/rules/*.md`; a generated rule the sync no longer writes is removed, `~/.gemini/GEMINI.md`, which
  agy loaded twice, is retired when the sync wrote it, and dead `~/.agents/skills` links into `skills/` are removed),
  idiomatic subagents (`~/.gemini/config/agents/*.md`, `~/.codex/agents/*.toml`, `~/.copilot/agents/*.md`,
  `~/.config/opencode/agents/*.md`, omitting self-relays), universal `harness` MCP across all five configs,
  `~/.gemini/antigravity-cli/settings.json` baseline, Copilot path-scoped instructions
  (`$COPILOT_HOME/instructions/*.instructions.md`), the Codex (`$CODEX_HOME/config.toml`) and Copilot
  (`$COPILOT_HOME/settings.json`) settings baselines, and the `~/.claude/bin/{agy,codex,copilot,opencode}` launcher shims
  (a binary found at a shim's path is moved to `state/backups/bin/` first). Codex and Copilot paths come from
  `paths.CodexHome()` and `paths.CopilotHome()`. Check drift with `claude-code doctor agent-sync`.
- **Same core text everywhere:** every agent loads `CLAUDE.md` and the `tier: core` rules of `rules/manifest.json` in each
  session. Claude reads the files; OpenCode lists them in `instructions`; Copilot gets them with `applyTo: '**'` and
  Antigravity with `trigger: always_on`; Codex, interactive Pi and Qwen have no such channel, so
  `vendorcfg.ProjectInstruction` puts the rules after `CLAUDE.md` in their one instruction file. The only text the
  others get and Claude does not is that function's two-line preamble. `claude-code doctor agent-setup` names each core
  rule an agent does not load. Antigravity gets the harness slash commands as skills
  (`~/.gemini/config/skills/<name>/SKILL.md`), as Codex and Copilot do.
- **Launcher shims (`<verb> --launcher`):** `internal/gateway/launcher.go` `vendorLaunchers` lists, per vendor,
  the management subcommands that run the native binary unchanged; anything else launches with the overlays.
  `agy` parses the launcher's own flags and runs on its pin; `codex` and `copilot` parse none (`-p` is theirs), and
  `copilot` stays on its own login. A call that starts with `--provider <p> ... --` (the `bin/host/<provider>/`
  entry points) runs on that route; the vendor's protocol server (`app-server` for Codex, `serve` for OpenCode,
  `acp` for `agy`) starts with no per-session model flag, and `--version` or `--help` probes stay native.
  Mappings: Codex, Copilot and OpenCode launch and settings sync, below.
- **Antigravity launch overlay (`claude-code agy` / `claude-code gemini`):** translates `~/.claude/settings.json` on
  the fly into `agy --settings <JSON>`, layers vault `env` plus non-`CLAUDE_*` `settings.json` `.env` onto all launched
  and dispatched children, passes native `agy` subcommands straight through under `--launcher`, and warm-starts the
  loopback proxy daemon in the background on direct interactive launches.

## Which provider runs a subagent

| Launch path | Provider and profile | What picks the model |
| --- | --- | --- |
| In-context subagent (the host's `Agent` tool: `claude`, `Plan`, a wrapper's own loop) | The host session's, always | `model:` in `agents/<name>.md` or the tool's `model`: a tier on that provider |
| Dispatched leaf (`claude-code agents dispatch`) | The gateway planner's route: the agent's pin, or `--pool`, `--provider`, `--profile` | `--model` or `--tier`, else the route's |

- A first-party session (its environment has no `ANTHROPIC_BASE_URL`) runs every in-context subagent on Anthropic,
  whatever other providers are signed in. A session launched on a profile through the loopback proxy runs them on
  that profile.
- In a first-party session with the worker pools up, an in-context `claude` worker is told to run its brief as one
  dispatch on the Databricks pool and to finish it in the session only when that dispatch cannot run
  (`docs/reference/hooks.md` → the `guide` offload); a brief that says `in-context` stays on the host.
- Where a Databricks Claude model is verified (and the routing overlay does not set `subscription.offload` false), a
  Claude launch on its own sign-in goes through the proxy and its `sonnet`, `opus` and `haiku` aliases name
  Databricks-served ids, so an in-context subagent on one of those aliases runs on Databricks with the subscription as
  its last hop; a main model Databricks does not serve (`claude-fable-5-2`, the `5-6` ids) stays on the subscription
  (`docs/reference/providers.md` → Subscription-first billing, rule 9).
- A dispatch never inherits the host session's provider, so any session reaches any signed-in provider.
  `claude-code gateway resolve <agent> [--pool P]` prints the route a dispatch would take.
- Thin wrapper frontmatter (`model: haiku`, `tools: [Bash]`) governs only the wrapper's outer forwarding turn, never the
  dispatched target's model or tools: `claude-code gateway` picks the target model (override with `--pool native` /
  `--provider google`, `--pool databricks`, `--tier deep|frontier`, or `--model <id>`), and dispatches run with full
  native tools (`--tools=true` default).
- Work that must run on another provider than the host's goes through `agents dispatch`: from Bash with
  `--background`, or through a roster agent that relays it (`agents/claude.md` → Relay Dispatch; the four wrappers
  always dispatch). Name the pool, provider or profile in the request and the agent passes it as a flag.
- Owner default (2026-12-07): fan-out leaves—and any dispatch when the Databricks arm, Databricks pool, or
  Databricks models are requested—must use Databricks serving-endpoint models (`/serving-endpoints` only, never AI
  Gateway or first-party pins). Pass `agents dispatch --pool databricks` (or have the `claude` agent relay); an
  in-context leaf in a non-Databricks session runs on the host's provider. Preview the served model id with
  `claude-code gateway resolve <agent> --pool databricks`.
- To see what ran: `claude-code agents dashboard --tree --status running` lists each leaf's served model id and
  `provider·profile`.

## The one contract (`internal/core/subagents`)

Every driver implements `Driver`:

| Method | Returns |
| --- | --- |
| `Agent()` | The agent it runs (a Pi driver returns the requested agent) |
| `Runners()` | The runners it serves |
| `Abilities()` | Its native `AbilityRow`s |
| `Start(ctx, LaunchSpec)` | A `SessionHandle`: `Events`, `Steer`, `Cancel`, `Wait`, `Close` |
| `Version(ctx)` | The vendor binary's version |

`LaunchSpec` is fully resolved: route, workdir, prompt, tools, live, budget, ability plans. A driver selects no route
and reads no credential; `Env` is launch-only and never reaches a record. `Wait` returns partial output on failure.

A hand-back (`subagents.Handback`) whose change needs a path outside its order's `owns` stops before editing that
path and returns status `NEEDS_CONTEXT` with each repo-relative path in `needs_owns` (omitted otherwise).
`HandbackShape` shows the field to the leaf and the Report Contract in `agents/claude.md` states the rule. The
scheduler reads the field, never the summary; the widening rule is in
[workflow.md](workflow.md#widening-an-orders-owns-needs_owns).

## Drivers and their runners (`internal/driver/*`)

| Package | Agent | Runners | Mechanism |
| --- | --- | --- | --- |
| `driver/claude` | claude | `cli` | Vendor CLI headless over stream-json |
| `driver/codex` | codex | `cli` | Vendor CLI |
| `driver/copilot` | copilot | `sdk` | Copilot Go SDK; no other package imports it |
| `driver/gemini` | gemini | `cli` | `agy` CLI headless |
| `driver/opencode` | opencode | `serve`, `cli` | Warm `opencode serve` pool (stops after 15 min with no session, restarts on the next lease; backoff after a failed spawn or a server that dies before a health check passes) with leased sessions; `opencode run` |
| `driver/pi` | any agent | `pi` | Pi coding agent over RPC |
| `dispatch/exec` (`NewHTTP`) | any agent | `http` | One streaming request to the loopback proxy; no vendor CLI |

`driver/registry.New(drivers...)` indexes drivers by agent and runner; two drivers for one pair is an error. It
imports no driver package: the caller builds each driver with its constructor and passes it in.

A stage `output` schema (`LaunchSpec.OutputSchema`) on runner `pi` stages the zero-dependency TypeScript SDK units
(`mods/shared/{pi,pi_ipc,pi_tools,pi_turn}.ts`) and talks over a same-UID `0600` Unix socket (`CLAUDE_CODE_PI_IPC_SOCK`,
`pi.IPCMux`) backed by bounded Go worker goroutines (0 child `.hookd`/`claude-code` spawns per tool call). The
`handback` tool takes the schema as parameters; its arguments become `Completion.Answer`. On the warm pool `pi_turn.ts`
handles `/turn-setup` (`PoolRequest.Schema` and `PoolRequest.System`), routes isolated `"harness-ops"` classifier calls
fail-open to Open-Jev (R40), and the next `new_session` drops turn state. Other runners, and a Pi model that skips the
tool, return through trailing JSON (`workflow.DecodeHandback`).

A Pi run keeps a session like the other runners: its record carries `session_id`, the file lives under
`state/pi/sessions/`, and `--session <id>` from the same working directory continues it (a warm worker's turn and a
cold run share that directory).

The daemon's warm Pi pool reads its bounds from the active agent pool's leaf tier (`agent_pools`,
`docs/reference/providers.md`): at most `max_workers` workers (12), and a worker idle for `idle_ttl_seconds` (600) is stopped
by a timer until `warm_workers` (2) are left. A burst above the cap still starts a worker for each turn and stops
the extra ones on release. A pooled turn with `--session <id>` loads that session's file through Pi's
`switch_session` when the file exists; an id with no file starts cold under that id. A session change an extension
cancels fails the turn. Live `Steer` is supported on both cold and pooled turns via per-worker `cmdCh` writer
goroutines, `Pool.Steer`, and `POST /_workers/steer` (`claude-code agents steer <dispatch-id> "<prompt>"`).

**Limits follow progress (owner, 2026-12-15).** `--timeout` is the time asked for, not a cut. A run that still produces
events when it is reached gets half as much again, up to twice the time; one that has been quiet for two minutes, or has
used its extensions, is stopped and resumed in the same session to report what it found, changed and left open
(`internal/dispatch/exec/deadline.go`). So a long run is not killed while it works, a forgotten one still ends, and the
caller gets a report either way; the record keeps the `deadline` limit. A caller's own context (`--fanout-timeout`, an
order's deadline) is still a hard stop.

**A rejected report is sent back, not failed.** When a hand-back does not fit its schema, the session that wrote it gets
each field to fix (`changes[0].line: want <integer>, got "12"`) and the shape to fill in (`textx.SchemaProblems`,
`textx.SchemaShape`); if that session cannot go on or sends a report that still does not fit, one turn in a fresh
session gets the same with the earlier answer, so the repair never goes back to the session that just failed. An
output schema that cannot be parsed or resolved fails as `schema` with no further turn, since no answer can fit it. A
provider that refuses the schema itself is asked again with the shape in the prompt, and every later turn of the
dispatch keeps it there. A failure message carries the problems and the last lines the model wrote.

**A run that overflows its window gets smaller steps.** Agents compact at the route's `context_window`, but one step can
bring in more than compaction removes. Such a run starts once more in a fresh session told to open one file per step
(`exec.refit`).

**Gemini runs in a project of its own directory.** `agy` starts its shell in the folder of its project, whatever the
process directory is, and a headless run joins a shared project whose folder is the main checkout. The driver passes
`--project <id>` for the project of the work directory, else `--new-project`, and removes the project files of fan-out
trees that are gone (`internal/driver/gemini/project.go`).

**Harness agy runs keep their own conversation store.** The driver passes `--app_data_dir=claude-code`, so dispatched
leaves, probes and Jev calls are saved under `~/.gemini/claude-code/` and stay out of the Antigravity desktop and IDE
conversation list, which lists agy's default `antigravity-cli` store. Sign-in comes from the keyring and still applies;
an interactive `agy` keeps the default store.

**A claimed check needs a command behind it.** A hand-back whose `verify` says a command passed, from a run whose tool
calls could not have executed one, has those lines marked `(not run: no command was executed)`, and reported edits that
the work directory does not hold are added to `unfixed` (`exec.correctReport`).
An empty turn is also continued in its own session up to four times when the dispatch has a schema or tools
(`exec.continueEmpty`); the last time it is told to report with no further tool call.

**Every extra turn takes one path.** The retry loop (`exec.dispatchRun.walk`), the wrap-up, the refit, the schema ask,
the empty-turn continue and both repairs run through `exec.dispatchRun.turn`: it applies the turn's prompt and session
to the spec, runs the hop as try `len(tries)+1`, copies its usage onto the try and restores the spec. The wrap-up alone
also swaps the deadline, since a hop that earns more time (`exec.dispatchRun.moreTime`) must keep it for later turns.
Notes the code relies on:

- A stage, a step or a takeover has its own retry loop, so `walk` adds no same-route retries for them.
- A cooldown follows what the same login last failed with, not another login's error, and a retry whose cooldown would
  end past the deadline is not started. The cooldown note goes to the event log only. Rate limits get six times the
  base wait because they take tens of seconds to clear; quota holds outlast that wait and never repeat on the same route.
- A driver start failure defaults to transient because no work ran; a driver's `Kind()` can override it. Vendor CLIs
  can label any non-zero exit fatal, including a 502, so `transientByText` restores retries for transport failures.
- A driver can close its stream on cancellation before the event pump sees the context end; `hop` still records the
  cancellation. The first event ends startup stall, but later status heartbeats cannot reset the idle watchdog.
- The record's PID is this supervisor, its only writer: once it is dead no terminal write can race the reaper. A
  session id is saved the moment it streams, so a run lost mid-way keeps it for a takeover; a takeover's preface
  leads with the task taken over, as its first line becomes the record's description.
- `markStarted` records cold serve leases too: `ServeLease`'s boolean says warm, not present. An unchanged route and
  lease need no second save because the initial record already holds them. `finish` totals usage across tries and
  keeps the answering try's usage separately; absent a returned session, it uses the launch's ID, since a streamed
  ID left in the live record may belong to another hop.
- A work directory outside Git is valid and produces no changed-file list. In Git's `status --porcelain -z`, rename
  and copy records put the source path in the next entry, which `changed` skips after recording the destination.
- Answer and partial output are masked whole at the end, so a secret split across streamed deltas is caught there. Each
  launch value is also masked in its JSON-escaped form, since `Raw` carries vendor JSON; a mask that breaks the JSON
  drops `Raw` and keeps the typed fields.
- `--runner http` sends the prompt as one streaming request through the proxy, on any wire, with no vendor CLI: use it
  for a question, a judgment or a workflow stage with an `output` schema. It has no tools (`--tools` is off) and no
  session to resume, so it is planned only when named, never by `auto` or a fallback. A profile that lists its allowed
  runners must list `http`. Without `--effort` it takes the effort the routing table gives the model; a model's own
  default can reason for 5-10 s before its first word. The schema goes in the prompt and the answer is checked against
  it.
- The `http` runner sends `max_tokens` 16000 because the Anthropic wire requires it, and drops tool and lifecycle
  events, which a tool-less one-shot cannot have. A detached run's tailer gets two poll intervals after the process
  exits to flush its last lines.

`agents dispatch --live` keeps the session open after its turn, on `state/live/<dispatch-id>.sock`: each `agents steer`
then runs one more turn and prints its answer, and the session closes after 10 idle minutes or on `agents cancel <id>`.
Only agent `claude` on runner `cli` can hold one, so `--live` picks that runner when none is named; another runner prints
the `--session <id>` that continues its session instead. Steering a dispatch that already ended names that command too.

**When Pi may be a cell's default runner.** `--runner pi` is opt-in. A cell (agent, provider, model family) gets Pi as
its default only after `claude-code doctor live --cell <agent>@<provider>/pi --runs 50 [--model M]` reports it
verified: every Pi run right on read and edit briefs (judged by the answer or the edited file, not the status), no
Pi run longer than twice the own runner's longest, no silence over 30 s inside a run, and the same record fields.
The check only reports; a cell that fails keeps its own runner.

## Codex, Copilot and OpenCode launch and settings sync

What `claude-code codex` / `claude-code copilot` and `claude-code agents sync` map from `~/.claude` onto each
vendor's own configuration, and what has no native equivalent. On Databricks, every agent's offered model list comes from
verified `ok` rows in `state/providers/reach.db` (`availableModels` for Claude, `model_catalog_json` for Codex,
`AGY_LLM_GATEWAY_MODELS` for Gemini, `OPENCODE_CONFIG_CONTENT` for OpenCode, verified list for Pi, and single-model BYOK
resolution for Copilot); multi-profile sessions share one proxy credential and print `(<n> profiles)`.

### Codex

`claude-code codex` reads `<ConfigDir>/settings.json` and appends native `-c key=value` UI overrides after the
permission overlay. An explicit passthrough `-c` or `--config` for the same key takes precedence without a second
harness override. `--effort minimal` becomes Codex's `low` in both interactive and driver launches. `--databricks <profile>`
(or `--databricks=<profile>`) selects a Databricks workspace profile inline alongside `--desktop` (Codex Desktop /
`com.openai.codex`), `--ide` (Antigravity IDE / Cursor / VS Code with `openai.chatgpt`), `--vscode`, and `--ghostty`
one-time launches: routed GUI sessions run on an isolated temporary `CODEX_HOME` and `--user-data-dir` (detached by
default; `--foreground` stays attached), leaving `$CODEX_HOME/config.toml` and existing windows untouched and revoking
the PID-bound proxy token on close. Persistent Databricks-only sync writes a `[model_providers.claude-code.auth]`
command table calling `claude-code gateway proxy --client-token codex --agent codex --secret`.
A routed `codex` launch and a `--runner cli` dispatch define their own provider, `claude-code-launch`
(`launch.CodexLaunchProvider`), by `-c` flags with `env_key`. Codex refuses `env_key` beside an `auth` table in one
provider, so sharing `claude-code` with that synced table made every launch fail to load `config.toml`.
The unified host (`host/codex-unified`) passes an `auth` command table by `-c` instead. It keeps the `claude-code` id,
so threads already recorded under it resume, and switches to `claude-code-host` (`unifiedCodexProvider`) only when
`config.toml` gives `claude-code` an `env_key`.

| Claude setting | Codex setting |
| --- | --- |
| `tui: fullscreen` | `tui.alternate_screen="always"` |
| Enabled `env.CLAUDE_CODE_DISABLE_TERMINAL_TITLE` | `tui.terminal_title=[]` |
| Positive `env.CLAUDE_CODE_SCROLL_SPEED` | `tui.mouse_scroll_speed` |
| `spinnerTipsEnabled` | `tui.show_tooltips` |
| `inputNeededNotifEnabled`, `agentPushNotifEnabled` | `tui.notifications`: boolean or enabled event names |
| `prefersReducedMotion` | Inverted `tui.animations` |

`claude-code agents sync --agent codex` splices these same keys into `$CODEX_HOME/config.toml`, backing up existing
content and preserving unrelated keys and comments, and writes explicit-only harness slash-command skills under
`$CODEX_HOME/skills/<name>/SKILL.md` with `agents/openai.yaml` (`policy.allow_implicit_invocation: false`) for
`verify`, `caps`, `fleet`, `lane`, `dbx`, `ultra-rotate`, `route-usage`, `chat`, and `dispatch`. `CODEX_HOME` also
selects the instructions, subagents, and MCP destinations; it defaults to `~/.codex`. Dry-run reports mapped keys and
losses without environment values.
The driver passes structured-output schemas through a temporary `--output-schema` file before `resume` and removes
the file after the child finishes or fails to start.

A launch that carries harness env also passes `-c shell_environment_policy.inherit="all"` and excludes the route
credential by name, because Codex's `core` policy hands the commands it runs a trimmed environment. `bin/codex` is a
shim for `claude-code codex --launcher`: management subcommands (`login`, `mcp`, `plugin`, `doctor`, ...) run the
native binary unchanged, every other invocation gets the overlay, and a caller's `-m` replaces the launcher's.

Status line: Codex has no command-driven status line; `tui.status_line` takes built-in item ids. When `settings.json`
has `statusLine`, the launch and the `config.toml` baseline set `tui.status_line = ["current-dir",
"model-with-reasoning", "context-used", "used-tokens", "context-window-size", "weekly-limit"]` (path, model, context
percent, tokens/size, 7d limit; ids from the 0.166.0 binary). `statusLine.command` has no hook equivalent and is reported
as a loss. Declared gaps: Scoped prose rules reach Codex through the harness guide hook;
Codex `.rules` files are execution policy. Custom prompts are deprecated in favor of skills and are not projected.
Theme, output style, permissions, hooks, plugins, and other unmapped settings are reported as UI mapping losses;
separate harness planes retain responsibility for permissions and hooks.

### Copilot

`claude-code copilot` exports `COPILOT_HOME` (`paths.CopilotHome()`, default `~/.copilot`) on every launch and
dispatch, passes the model in Copilot's dotted spelling on its own sign-in (`claude-sonnet-5.5`; Copilot answers a
dashed id with "Model ... is not available"), and leaves out its own `--model` or `--reasoning-effort` when the
passthrough carries one. A routed (BYOK or proxy) launch sets `COPILOT_PROVIDER_MODEL_ID` to the dotted id and
`COPILOT_PROVIDER_WIRE_MODEL` to the wire id, and unsets every other `COPILOT_PROVIDER_*` name a parent shell left.

`claude-code agents sync --agent copilot` writes, all under `$COPILOT_HOME`:

| Source in `~/.claude` | Copilot file |
| --- | --- |
| `CLAUDE.md` | `copilot-instructions.md` |
| `rules/*.md` with `tier: core` or `paths` in `rules/manifest.json` | `instructions/<name>.instructions.md` (`applyTo: "**"` or the globs) |
| `agents/*.md` | `agents/<name>.md`; `tools` kept, `disallowedTools` written as the remaining tool aliases plus `harness` |
| Harness slash commands | `skills/<name>/SKILL.md` (`disable-model-invocation: true`; `fleet` projects as `fleet-sync` to avoid built-in `/fleet`) |
| `settings.json` `env` (no `CLAUDE_*`), `env.CLAUDE_CODE_DISABLE_TERMINAL_TITLE`, `inputNeededNotifEnabled` / `agentPushNotifEnabled`, `effortLevel` | `settings.json` `env`, `updateTerminalTitle`, `notifications`, `effortLevel` (key-level splice, comments kept) |

A synced instruction whose rule is gone is removed, and a `skills/` link that repeats a skill `~/.agents/skills`
already serves is retired. `bin/copilot` is a shim for `claude-code copilot --launcher`: management subcommands
(`login`, `mcp`, `plugin`, `config`, ...) run the native binary unchanged, and anything else launches on Copilot's
own login with the overlay; `-p` stays Copilot's `--prompt`.

The status line is the harness's own: sync writes `statusLine` as `{type: "command", command: "<bin>/claude-code
statusline"}` unless the file already names another command, and `claude-code statusline` reads Copilot's live
usage from `context_window.current_context_tokens` and `current_context_used_percentage` (its `total_*` fields stay 0).

Declared gaps: prompt files are not read by the CLI; `mods/` plugins need Claude Code's hook module;
`permissions.ask` has no launch flag, so outside allow-all an ask row prompts only because it is not allowed. SDK
dispatches enforce `permissions.deny` in the session's permission handler (`CLAUDE_CODE_COPILOT_DENY_FLAGS`).

### OpenCode and the Pi runner

A routed `claude-code opencode --provider P` launch passes `--standalone` (unless the caller passes it or
`--server`): the shared background service owns its own config and env, so only a private server sees the inline
config. That config is built once (`vendorcfg.OpencodeRouteConfig` / `vendorcfg.OpencodeMultiWireConfig`) for the
launcher, dispatches and the warm pool, in OpenCode 2's native dialect: `providers.claude-code` with `package`, `env`,
`settings.baseURL` and one variant per effort level, plus `"formatter": {}` (which enables OpenCode's 26 built-in
formatters while preserving inherited user/project custom formatter entries); an effort rides on `agents.build.model`
and `agents.plan.model` as `provider/model#effort`. Writable `opencode run` launches also ensure `"formatter": {}` when
unset. The token travels as `CLAUDE_CODE_DISPATCH_TOKEN` (`launch.DispatchTokenEnv`), a name OpenCode does not
interpret; `OPENCODE_API_KEY` is neither set nor unset. An own-login launch refuses `--model` and `--effort` (the root
command takes neither) and names `--provider`, `--profile` and `/models`.

`claude-code agents sync --agent opencode` writes under `paths.OpencodeConfigDir()` (`OPENCODE_CONFIG_DIR`,
`XDG_CONFIG_HOME`, else `~/.config/opencode`):

| Source in `~/.claude` | OpenCode target |
| --- | --- |
| `CLAUDE.md` | `AGENTS.md` |
| `rules/*.md` with `tier: core` in `rules/manifest.json` | `opencode.jsonc` `instructions`: `~/` paths to the live files, no copies; stale worktree rule paths are retired while the owner's other entries stay |
| Harness slash commands | `commands/<name>.md` (`verify`, `caps`, `fleet`, `lane`, `dbx`, `ultra-rotate`, `route-usage`, `chat`, `dispatch`) |
| `agents/*.md` | `agents/<name>.md` with `name`, `steps` (`maxTurns`), `permissions` (from `tools`), `color`; `Plan` is skipped, because OpenCode ships its own; `explore.md` replaces OpenCode's, so search behaves the same in every CLI |
| `harness` MCP command | `mcp.servers.harness`; a bare `mcp.harness` from an earlier sync is removed |
| Default multi-language formatter | `opencode.jsonc` `formatter`: `{}` when unset (enables OpenCode's built-in formatters while keeping any existing `true`, `false`, or custom entries untouched) |
| `settings.json` UI keys, `theme/opencode.json` | `cli.json` `terminal.title`, `animations`, `scroll.speed`, `attention.notifications`, `theme`, each only when `cli.json` does not set it |

The hook plugin (`internal/assets/opencode/harness.js`) pushes SessionStart, UserPromptSubmit, and per-turn
PreToolUse/PostToolUse/PostToolUseFailure hook context onto `system` in `ctx.session.hook("context")`, which runs for
every model step; `generate` never runs for the agent loop. On `execute.after` it also applies
`hookSpecificOutput.updatedToolOutput` to `event.result` so secret masking, help trimming, and `ctxstore` output
compaction run natively. It sends `PreCompact` from the `compaction` hook. `event.HookInput` reads OpenCode's
`subagent` and `patch` tools.

OpenCode 2.5.1 loads file plugins lazily on the first prompt, not at server boot or session creation. Its
`plugin list` command lists package plugins, so an empty list does not prove that `plugins/*.js` files are missing.
Isolated checks on 2026-12-17 observed one setup per server and one hook call per session with the config directory
unset, explicitly set to the default, or written as equivalent slash/symlink paths. A different
`OPENCODE_CONFIG_DIR` replaces the global directory. The shipped hook's SessionStart memory context reached a local
fake upstream exactly once. These checks used private native-server instances; shared-service reload was not tested.

A child session (a subagent) gets SubagentStart from its awaited prompt hook, so the start context is in place for
its first step, and SubagentStop when its turn ends. `bin/opencode` is a shim for `claude-code opencode --launcher`:
every subcommand runs the native binary unchanged, and a bare `opencode` opens on its own login and the shared
service with the settings overlay (`OPENCODE_CLI_CONFIG_CONTENT`, only the keys `cli.json` leaves unset).

Pi is a runner: a tools-on Pi leaf gets `rules/worker.md` by name (`--append-system-prompt <file>`,
`gateway.PiInstructionFiles`), cold and warm, and keeps `--no-context-files`. That file is the short worker rule set
(owner, 2026-12-17): about 1.7 KB in place of the 35 KB of `CLAUDE.md` and the core rule files, which a leaf gets only
when `rules/worker.md` is missing. The manifest marks it `skip`, and its `paths` frontmatter keeps a Claude session
(which loads every unscoped file in `rules/`) from reading it, so no other agent is given it.
Because Pi runs with `--no-mcp`, the driver extension (`internal/driver/pi/tools.go`) registers native `glob`,
`websearch`, `graph_slice`, `ctx_search`, `run_goroutines`, `ctx_batch`, `verify_changes`, and `run_script` tools.
Its tool calls pass through `.hookd` from the driver's extension (`docs/reference/hooks.md` → Other agents' hook
files), so `settings.json` deny rows, the `rtk` rewrite, output masking, and `PreToolUse`/`PostToolUse` hook context
(path-scoped rules, post-edit polyglot formatting and lint matching OpenCode's built-in formatter set via
`analyze.FormatFiles`, and claim overlaps) apply. `event.HookInput` reads Pi's `edits: [{oldText, newText}]`.

`bin/pi` is a shim for `claude-code pi --launcher`, so a host that runs Pi itself (T3 Code's `pi --mode rpc`) gets the
harness's routes. Management subcommands and probes (`auth`, `config`, `install`, `list`, `mcp`, `update`,
`--version`, `--help`, `--export`) run native Pi unchanged. Any other launch writes one provider per profile, surface
and wire into `paths.PiDir()/models.json`, from the closed inventory's verified Pi-runner entries and pointed at the
loopback proxy. Each provider's `apiKey` is `$CLAUDE_CODE_DISPATCH_TOKEN`, and that value marks the entries the
launcher owns: a later launch replaces only those, and a provider of the owner's with the same name wins. The launcher
then execs Pi with a proxy token bound to that PID. Interactive Pi keeps the owner's own sessions, extensions and
skills.

`claude-code agents sync --agent pi` gives interactive Pi the harness in two parts under `paths.PiDir()`:

- `extensions/claude-code-harness/` mirrors `mods/`: `shared/*.ts`, `autocompact/index.ts` and an `index.ts` that loads
  `mods/shared/pi_standalone.ts`. It registers the harness tools, sends tool calls to the daemon's hooks over
  `<StateDir>/ipc.sock` (fail-open when the daemon is down), and adds `/dag`, `/milestone` and `/autocompact`. Edit the
  sources in `mods/` and sync again; nothing in the copy is written by hand.
- `prompts/<name>.md` holds the harness slash commands (`vendorcfg.ProjectPiCommands`). `/dag` is left out because the
  extension owns that name; it shows the goroutines patterns only.

Declared gaps: path-scoped rules reach OpenCode through the hook plugin only; OpenCode has no status line setting.

## Abilities and `Bind`

Abilities: `fan_out`, `code_mode`. `Registry.Bind(ability, via, route)` decides who implements one:

- `via` empty or `harness`: the harness's own implementation (the default). `fan_out` fits any route;
  `code_mode` needs runner `pi` (using Pi's `builtin:codemode` QuickJS sandbox, or a custom `CodeModeExt`).
- `native`: the route agent's own row (`opencode` enables QuickJS codemode via `OPENCODE_FLAGS=full_codemode`); a named
  agent id binds that agent's row.
- Multi-language codemode (`bash`, `sh`, `python`, `javascript`, `go`), single-agent barrier-free goroutines DAGs
  (`run_goroutines`, `--goroutines`, `/goroutines`), and Meta-MCP tool composition are available to
  any agent via `claude-code agents codemode --mcp` (`run_script`, `run_goroutines`, `list_tools`, `search_tools`,
  `describe_tool`,
  plus a loopback RPC bridge for `import codemode`, `CODEMODE_JS`, and
  `--call`/`--store`/`--load`/`--goroutines`/`--swarm`) or `--exec` (`mods/codemode`).
  Batch Pi leaf fan-out (`agents codemode --swarm` / `/swarm`) reads `agent_pools.leaf`, runs with
  cooldown retry and profile spread, and reuses completed parent-keyed leaves from `state/dispatch/` when
  `resume` is enabled (`--swarm-status [parent]` reads child leaf outcomes).
  Upstream sessions are held by `mcp.Manager` (`internal/tools/mcp/manager.go`), which the workflow MCP mount shares;
  `--mcp --cache D` keeps read-only upstream results for `D` (off by default, typed as `mcp.ManagerConfig`).
- A native row binds only when `verified` (live-checked), its runners include the route's, and `direct_only` matches.
- When nothing fits, the plan has `applied: false` and a reason naming who can; the dispatch still runs without the
  ability. Nothing is substituted.

## The dispatch record (`subagents.Dispatch`, written by `dispatch/exec`)

One attempt at `state/dispatch/<DispatchID>.json`, events beside it: id, trace, status (`running`, `ok`, `failed`,
`canceled`, `lost`) and error kind; route, requested overlay, `RoutePlan`; budget, limit hit, usage, spend, context;
ability plans; partial output; session, workdir, PID, owner; launch receipt (env names only); serve lease
(`serve.path` is `leased` on a warm server or `cold` after a warm miss); changed files; duration; translation losses.
Credential values are never written. `owner` is the host session that started the dispatch (`CLAUDE_CODE_SESSION_ID`)
and `description` is the task's first line, scrubbed and cut to 96 characters: the two fields a view needs to place a
dispatch under its session and name it.

`claude-code agents dispatch` tries a failed dispatch again up to `--retries N` times (default 1, 0 to 3;
`exec.Supervisor.WithRetries`): on the plan's next hop when `--fallback` planned one, else on the same route after a
cooldown (5 s, six times that after a rate limit, jittered; a login already tried in this dispatch is never hit again at
once). A canceled dispatch, a budget cutoff other than a stall, a `quota`, `usage`, `schema`, `context`, `fatal` or
`timeout` failure and `--fallback none` get no retry (owner, 2026-12-13); a `fatal` whose error reads as a 502, a 503 or
a transport break (`exec.transientMarks`: connection reset, unexpected EOF) is recorded as `transient` and retried.
Callers with their own retry loop (review, workflow stages, takeover) pass 0. The record's `plan.hops` lists every try,
`usage` sums them, `answered_usage` holds the last try alone, and `agents result` prints one `try N` line each. A
launch's proxy token names its try (`auth.SessionClaims.Try`, from `LaunchSpec.Try`), the proxy writes it on the usage
row (`meter.UsageRow.Try`), and `claude-code usage --by dispatch` lists each try's share under a dispatch that made
calls on two or more tries. A warm Pi worker shares one token across dispatches, so it names the turn's dispatch and try
in the `X-Harness-Dispatch` and `X-Harness-Try` request headers (`servers.HeaderDispatch`), which the proxy reads when
the token names no dispatch; the row's agent is then the dispatch's own (falling back to `X-Harness-Agent-Type` when the
dispatch id ends in `-leaf`). Warm `opencode serve` slots prefix their proxy `baseURL` with `/s/<slot>` so the daemon
resolves the active lease's `dispatch`, `try`, and `agent_type` per slot.

## Mods and the dispatch band (`mods/`)

`mods/` is one Claude Code plugin, `harness-mods` (`mods/.claude-plugin/plugin.json`, `mods/hooks/register.tsx`).
Each mod is written against the `Host` type of `mods/shared/host.ts` and reads only the CLI's versioned JSON;
`register.tsx` is the one file that binds `Host` to the engine, and its `MODS` list names the mods it loads:
`statusline`, `dispatch-spawn`, `agents-chat`, `codemode`, `dag-flow`, `slash-usage`, `image-peek`, and
`autocompact`.

- **Status line (`mods/statusline`):** draws `user:short-path | full-model-id · ctx bar | +adds -dels` directly in
  `ui.render` (`StatusLine`) with O(1) frame memoization, live `session.measure` token/window/rate-limit updates (zero
  API tokens), middle-dot level path shortening (`~/·/<base>`, `~/··/<base>`), full served model ids without profile or
  provider labels, and single-flight debounced `claude-code statusline --format json` probes on file/shell mutations.

- **Auto-compaction (`mods/autocompact`):** dual-runtime mod supporting both Claude Code (`Host` via
  `mods/hooks/register.tsx`) and interactive Pi (loaded by `mods/shared/pi_standalone.ts` via the local zero-dependency
  `ExtensionAPI`, `ExtensionContext`, and `@earendil-works/pi-ai` `streamSimple`/`completeSimple` contracts in
  `mods/shared/pi.ts`). Size-based compaction is the host's own (Claude Code: `autoCompactWindow` x
  `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE`, owner 2026-12-14); the mod only runs `/milestone`, a consolidating compaction
  after the next completed turn, and `/autocompact` shows that status.
- **Loading:** every Claude launch sets `CLAUDE_CODE_PLUGIN_DIRS` to `<config dir>/mods`: the `anthropic`, `claude`
  and `databricks` verbs and the `bin/claude` shim (`claude-code claude --launcher`), print runs included. A value
  the caller set is kept. A headless session (`-p`, a dispatched leaf) loads the plugin and starts only the tool mods
  (`ALWAYS_ON_MODS`: `codemode`, `dag-flow`). A session
  started by the native binary alone has no mods: `claude-code doctor mods` warns on the session row, and
  SessionStart shows `mods not loaded: …` once.
- **Lifecycle:** a mod that throws at start is reported once as a toast `harness-mods: <mod>: <error>` and the rest
  still load. `session.end` disposes the mods only when the process stops; `clear`, `resume` and `logout` keep them,
  since no `session.start` follows. Mods read `CLAUDE_CODE_BIN`, `CLAUDE_CODE_AGENT`, `CLAUDE_CODE_PLUGIN_DIRS` and
  `CODEMODE`; a name missing
  from `envOf` in `register.tsx` reads as unset.
- **Goroutines dag flow, single agent or subagent (`mods/dag-flow`):** watches `run_goroutines` and `ctx_batch`
  calls with Airflow-style `>>`
  stage topology, critical-path depth, writer/rule counts, cycle/missing-dependency warnings, and bounded session
  history. A collapsed call's row is a tree: `⌄ ◐ goroutines <description> · <n> tasks` with its duration at the
  right edge, then one `├─ ✓ <key> <what it runs>` line per task or command (`◐` running, `✓` done, `✗` failed);
  ctrl+o shows the full input. `/dag [status | plan <file> | workflow [<skill>] | split <path>...]` previews
  versioned (schema 1) plan waves, workflow stages/lifecycles, and `graph split` layers; `/ultra-rotate` supports
  `--dry-run`, `--tier`, `--no-databricks`, `--no-offset-gemini`, and `--gemini-api`.
- **Dispatch controls.** On the terminal, `dispatch-spawn` draws the session's standalone dispatches in
  `PromptHint`. It polls `claude-code agents dashboard --tree --status running --owner <session> --format json`
  every five seconds. The window holds up to eight rows and an overflow count. Click a row or use Shift+Down
  and Enter to toggle its drawer. Plain Down stays with Claude when its manage hint is present. Switching
  native transcripts clears the dispatch selection and releases the drawer's `agents tail` follower. Neither
  closing the drawer nor losing a selected row transfers the stop action to a sibling.
  When the read fails the band shows `dispatch: could not read the tree: <reason>`. A
  dispatch shown in an engine agent's row is left out of the band. Records with `evidence.schema: 1` show active
  tools and time since text or a tool transition; the band lists running dispatches only, so terminal evidence notes
  (`read-only violation`, `missing result`, `silent no-op`, `no edits observed`) show in `agents result`, not the
  band. Pure status heartbeats do not reset the idle watchdog, and active in-flight tools defer idle cutoffs until
  wall-clock deadline.
- **Agent rows & subagent drawer:** in `native` mode (default, toggled live via `/subagent-row [native|legacy|off|status]`
  or `/dispatch mode ...` and `CLAUDE_CODE_AGENT_ROW_MODE`), `mods/hooks/register.tsx` captures exact `agent.spawn`
  receipts (`tool_use_id -> agentId, model`) after permission review with zero subprocess spawn for in-context
  subagents, rewrites `AgentRow` `props.label` inline as `<model>: <activity>`, and writes
  per-agent receipts to `mods/.runtime/agent-names/` for `mods/settings.json`'s `subagentStatusLine`
  (`bin/.hookd --subagent-statusline`, `<5 ms` Go binary) so Claude's native bottom subagent panel matches. Thin
  wrappers (`codex`, `copilot`, `gemini`, `opencode`) upgrade to their linked child dispatch's served model rather than
  showing the outer Haiku shell. Switching to `legacy` keeps the pre-existing `.hookd --served-model` child-row
  fallback beneath `AgentRow` (`└ ● <model>`) and yields the bottom drawer back to stock Claude. Active subagent
  dispatches (`├ ● …`) and native background Bash tasks (`<description|cmd> <age>`) continue rendering beneath
  `AgentRow` in both modes and clear on `TaskStop`, `session.append` (`task-notification`), or when the subagent ends.
- **Opening a transcript.** In native mode the fullscreen terminal shows **Open agent ↗** beside an individual
  background Agent result at 70 columns or wider. The `ToolResult` hook retains the host result and sends its
  exact `agentId` to `$.ui.view` on press. The native task rows also open directly, including a wrapper's own
  transcript when its child line is clicked. For grouped launches or narrower screens use those rows.
  `/subagent-row off` removes the result action and `/subagent-row native` restores it.
  Claude Code 2.1.350 rejects dispatch IDs in `ui.view`, additions to `AgentRow.rowIds` and assistant tool calls
  in `session.append`. Standalone Pi and OpenCode dispatches therefore retain the existing drawer. They have
  no native transcript or native launch announcement. The statusline mod does not own any of these controls.
- **Message rows:** the engine's collapsed row for a subagent's hand-back (`Message from @copilot`) gains the
  subagent's last dispatch after the name: `Message from @copilot databricks-claude-sonnet-5-5: Goal: cut CPU…`
  (`Host.ui.labelMessages`, `ui.render` `UserMessage`). The label is kept after the dispatch ends: from a read that
  saw it running, or read by the id a subagent's `agents dispatch` call printed (`agents result --format json`). A
  row is matched to the sender's dispatch its body names, else to the only dispatch kept under that sender name. Two
  same-named subagents with no id in the body, and the expanded row, keep the engine's own row.
- **Row.** The mod shows the roster type, served model, task, available metrics and age, for example
  `○ gemini    databricks-gemini-3-8-flash: Inspect rendering  3m05s`. The dispatch label comes from
  `agent_type`, falling back to `route.agent`. Pi is a runner only. A request for `--agent gemini` keeps
  `gemini` through an OpenCode coordinator and a direct worker. A request for `--agent opencode` shows
  `opencode` on either path. Native rows use the engine's type. The main session's background Bash tasks
  get a band row under the session's served model ID because the engine draws no `AgentRow` for `main`. A subagent's background
  task stays a child row under that subagent's `AgentRow`. `mods/tests/dispatch-spawn.test.ts` renders each row kind
  as text and pins the shape.
- **Agent tool labels:** the host already shows the roster agent type, so a subagent's `description` is the served
  model id and a few words (`databricks-claude-opus-5-5: proxy cooldowns`), never the agent name again or the
  whole task.

## Commands

```bash
claude-code agents abilities [--format text|json]                    # native rows per agent plus the harness row
claude-code agents dispatch [--background] [--agent A] [--provider P] [--profile P] [--model M] [--runner R]
  [--tier T] [--effort E] [--pool P] [--fallback F] [--direct] [--role R] [--session ID] [--takeover ID] [--retries N] [--timeout D]
  [--ability K[=V]]... [--workdir D] [--brief <file|->]... [--policy fail-fast|collect-all] [--collector D]
  [--peer NAME] [--dry-run] [--format text|json] -- <task>
claude-code agents wait [--timeout D] [--peer NAME] <id>...
claude-code agents tail [-f] [--text-only] [--tools] <id>
claude-code agents result [--format text|json] <id>
claude-code agents cancel [--timeout D] <id>...
claude-code agents status [--reap] [--dir D] [--peer NAME] [--format text|json]
claude-code agents trace [<dispatch-id>] [--dir D] [--limit N] [--format tree|json]
claude-code agents dashboard [--tree] [--dir D] [--status S[,S]]... [--owner SESSION] [--detail] [--peer NAME]
  [--format text|json]
claude-code agents sync [--agent all|codex|copilot|gemini|opencode] [--dry-run] [--replace]  # skills, hook files
claude-code agents codemode [on|off|status|--exec|--mcp|--call|--store|--load]
claude-code agents copy [<from>:<to> | --to-desktop | --discover | --from A[,B|all] --to C[,D|all]] [--kind K,...]
  [--scope user|workspace|both] [--conflict skip|prefix|replace] [--plugin-name N] [--link] [--flatten-rules]
  [--bridge-sse] [--apply] | --rollback RUN
claude-code agents claims|asks|failures                               # advisory claims, owner asks, failures
```

`agents dispatch --takeover <id>` continues a stopped or lost dispatch: it takes the prior's agent, workdir, lane,
login and model (route flags given win), resumes its vendor session when every hop is the prior's agent and runner,
and prefaces the prompt with where the prior stopped. A sweep (`agents status --reap`, `agents wait`, `agents
dashboard`, the dispatch band's poll) that marks a record `lost` starts one background takeover of it, as the
prior's owner session so the row shows in that session's band; a takeover is never itself taken over, and a lost
record with no `session_id`, or one whose takeover did not start (`<id>.takeover-failed`), is left to the owner
session (owner, 2026-12-13); a sweep over a non-default `--dir` starts none. The record keeps `session_id` from
the stream's first mention, so a run killed mid-way can resume.

`agents dispatch` picks its tier of the active agent pool from the trace (`internal/agents/subtree.go`
`ChooseSubtree`, `subtreeRole`); there is no `--pool-role` flag. Every single tools task goes through the opencode
middle (`runner: serve`), which roots its own sub-tree at level 1 and hands the work to pi workers (owner,
2026-12-24): the middle is there to watch a worker for a timeout or an exit with no result, and its tokens stay on the
pool's Databricks models. That holds for an explicit `--runner pi` and, by default, for a task that names no runner,
provider or profile and whose own plan would start on pi (`defaultsToPi`). The exceptions run without a middle: a task
that names `--model` runs straight on pi with that model (owner, 2026-12-17), as do `--tools=false`, `--live`, a
resumed session, any other named runner, provider or profile, and a dispatch whose parent is a middle.

Whether the middle fans out is decided before it starts, not by the coordinator (`fansOut`): `--mode fan-out`, a
`guide.ComplexityTier` of `medium` or `high` on the task (a brief is scored on its goal), or owned paths in two or more
folders make its first instruction a split into worker briefs; anything else is "one part", given unchanged to one
worker (`coordinatorOne`, `coordinatorSplit`).

When the middle cannot run, the dispatch still does (`fallBackFromMiddle`): if opencode is not installed or the
middle's route has no hop, the task runs on pi directly, and if pi has no route either a defaulted task runs on the
route as asked. A middle that ends before its first model call, or ends `ok` with no worker record under it, is run
once more on pi directly under a new dispatch id (`leafAfterDeadMiddle`, `middleFault`). Each fallback prints a
`notice only` line on stderr that says no coordinator is watching.

A `plan run` order follows the same chain (`planOrderRoute`): the middle, then pi directly, then the order's own route
when it named no runner. `plan run --dry-run` shows the fallback under the order's preflight row (`note` in JSON), the
run prints it as a `notice only` line when the order starts, and an order fails the preflight only when no step of the
chain has a route.

A `--runner pi`
dispatch whose parent is a middle runs as a pi worker (level 2, `worker: true`) with `agent_type` set to the caller's
`--agent`. A worker's own `--runner pi` opens a new sub-tree, under the absolute depth cap. The tier's route (runner
`pi` on the Databricks pool at tier `fast` for a worker) fills every route flag the call leaves unset, and the
roster's default model is not applied. With two or more `--brief` files on `--runner pi` the fan-out takes the leaf
tier's caps: at most its `max_workers` leaves at once, a failed leaf tried once more after the cooldown, and, when the
tier sets `spread_profiles`, each running leaf counted against its login so the next leaf is planned on the least
loaded one. The report's `leaves` rows each carry the leaf's own `handback`. Each leaf record carries `trace.parent`,
so `agents trace <middle id>` lists a middle's leaves after a restart and `agents result <leaf id>` prints each
answer.

The middle's system prompt (`coordinatorPrompt`, `coordinatorBrief`) gives the worker dispatch command with the
caller's `--agent`, its route flags and `--parent <middle id>`, and a per-worker `--timeout` of half the middle's
remaining time (`workerTimeout`: minimum 1m, 30m total when the middle has no deadline). A worker that times out is
restarted once; after a second timeout the middle splits its part or reports it unfixed. When stuck it batches work in
code mode. The records show the shape: the middle is an `opencode` record on `serve`, and each worker is a child
record with `parent` set to the middle and `agent_type` set to the `--agent` (a codex worker reads `agent_type
codex`, runner `pi`, level 2, `worker: true`).

A dispatch's depth comes from the trace, not the environment. A child process gets only `CLAUDE_CODE_DISPATCH_ID`
(`internal/agents/jobs.go` `ChildEnv`); `Nest` reads the parent's record (`state/dispatch/<id>.json`) and derives the
child with `subagents.Trace.Child` (depth + 1, level + 1, same `root`; `internal/core/subagents/run.go`). A root
session's dispatch is depth 1, and the record keeps `trace.depth`, `trace.root`, `trace.level` and `trace.worker`.
Two `agent_pools` bounds apply: `max_depth` is the absolute cap on trace depth (default 6,
`route.PoolTopology.EffectiveMaxDepth`), and `max_levels` bounds the level inside one sub-tree (default 2,
`EffectiveMaxLevels`). `CapDepth(ctx, plans, trace, errw)` turns `fan_out` off past either: the dispatch is reported on
stderr and still runs, as a leaf, and its `fan_out` plan reads `applied: false` with the reason.

`agents dashboard` is the one agents view (dispatch tree, sessions, lanes, proxy and vault, usage); `--tree` prints the
dispatch tree alone (`--status` or `--owner` imply it), and a row matching both keeps its subtree and ancestors.

`agents dispatch --mode goroutines --brief <file>...` schedules briefs (`key`, `after`, `owns`) barrier-free across
bounded worker slots ordered by critical-path depth, holding briefs whose `owns` overlap an in-flight writer and
landing each completed writable patch incrementally so downstream briefs start from the advanced collector tip.

A multi-brief dispatch prints, under its `fan-out: status=…` line, each leaf's id, status and hand-back (summary,
`unfixed`, `needs_owns` or its error), so the caller reads the results without `agents result`.

A multi-brief dispatch without `--collector` puts the combined edits in the caller's folder, uncommitted, and leaves the
index alone (`deliverFanOut`, `internal/agents/folder.go`). When the run did not end `ok`, or a file it changed already has
uncommitted changes there, it touches nothing and keeps the edits under `refs/lanes-kept/fan-out-<tip>`; the report's
`delivery` (`applied`, `files`, `ref`, `reason`) and the text output say which, with the command that takes them. With
`--collector` the edits are commits in that worktree, as before. When the caller can already name the parts, briefs
are the faster fan-out: no coordinator plans or re-checks the work.

`agents dispatch --mode loop --brief <file>...` sends the briefs again on their own hand-back until it carries
`done: true`, `--until <When>` holds (`round`, `status`, `done`, `summary`, `unfixed_count`, `files_count`), or
`--max-iter` rounds ran (default 3); `--loop-timeout D` bounds all rounds. The report's `loop` gives the exit
(`status.LoopExit`) and the round count. A later round or `--wave` gets the hand-back before it at the end of its
prompt. `--fanout-timeout D` is the wall clock the leaves of one fan-out share (each wave, each loop round): a leaf
still running then is canceled, and the finished ones are merged and consolidated as usual (`pattern.Options.Timeout`).

`--dry-run` prints the resolved route plan and ability plans without starting a driver. `--peer <name>` targets a paired
remote host configured via `claude-code remote devices --connect`.
