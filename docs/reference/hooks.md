---
scope: harness
paths:
  - "cmd/hookd/**"
  - "internal/hooks/**"
  - "internal/core/event/**"
  - "mods/**"
---

# Hook Registry (`.hookd`)

How to add, change or remove a hook module, what each one does, how `.hookd` is wired into every agent, and how it is
checked. Design:
`plans/claude-code/archive/2026-12-04-schema-memory-hooks.md`.

## Authoring a module

Steps to add, change or remove a hook module.

**Add or change**

1. Extend the module in [Modules and events](#modules-and-events) that owns the event or concern
   (`rules/principles.md` → Extend before adding). Only when none fits, create `internal/hooks/<name>` with
   `New(Options) event.HookHandler` (`Name()`, `Events()`, `Handle(ctx, in) (event.HookDecision, error)`).
2. Return `event.ActionAllow` when the event does not concern the module; honour `ctx` cancellation.
3. Read the payload through `event.HookInput`'s typed fields; add a missing field there, never parse `Raw`.
4. Register the constructor in `cmd/hookd/wire.go` in run order: `defaultHandlers` and each `handlersForEvent` case.
5. Report as context or `systemMessage`; never add a deny, ask, block or wait.
6. Update the table row and the module's section below in the same commit.

**Remove**

1. `claude-code graph dependents internal/hooks/<name>`; move what another module still needs.
2. Delete its constructor from `defaultHandlers` and every `handlersForEvent` case, then the package.
3. Delete its table row and reference section; repoint links (`rtk rg -n 'hooks/<name>'`).

**Verify (both)**

```bash
go build ./... && go vet ./... && go build -o bin/.hookd ./cmd/hookd
bin/.hookd --describe      # per event: modules in run order and budget_ms
make install               # settings entries follow `.hookd --events`; syncs the other agents' hook files
claude-code doctor hooks   # hook-wiring, hook-probe, hook-errors
printf '%s' "$payload" | CLAUDE_CODE_HOOK_AGENT=codex bin/.hookd PreToolUse   # real payload, another agent
cd mods && tsc --noEmit -p . && cd .. && make test FILES=x   # when a mod shares the event or concern
```

**Mods and `.hookd`**

Many hook features are built as mods (`mods/`, [skills/mods/SKILL.md](../../skills/mods/SKILL.md)) as well as, or
instead of, a `.hookd` module. A mod runs only inside Claude Code (and Pi through `mods/shared/pi.ts`); `.hookd` is
what codex, copilot, gemini and opencode's hook files call. A change on either side checks the other: when a mod and a
module share an event or concern, confirm the behaviour through a `.hookd <Event>` probe for the other agents and
through the mod in a live Claude Code session. Only one side adds a given text to a prompt: neither sees what the other
added.

Where the built-in `sec-default` mod is seated (managed settings, or a Team or Enterprise organization), Claude Code
sends `prompt.compose`, `prompt.section`, `prompt.context`, `prompt.attachment`, `skill.prompt` and `classic.*` past
every user mod. Measured 2026-12-15 on 2.1.347: a `prompt.compose` section reached 0 of 10 sessions. `prompt.submit`
(`context`) and a mod's own tool descriptions do reach the model; `turn.start` only observes.

## Modules and events

Run order is registration order in `cmd/hookd/wire.go`; a module runs only for the events it declares.

| # | Module | Events | Effect |
| --- | --- | --- | --- |
| 1 | `rewrite` | PreToolUse | Rewrites Bash commands through `tools/shellwrap` ([rtk.md](rtk.md)) and `zsh -c` -> `bash -c`; raises `timeout`; advises single-file `Read` and fan-out `--pool databricks`; prefixes `Agent` `description` with served model id |
| 2 | `guide` | UserPromptSubmit, PreToolUse, InstructionsLoaded, SubagentStart | Adds matched sections; records host-loaded files and core set at window start |
| 3 | `remember` | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, Stop, PreCompact, SessionEnd | Memory; handoffs |
| 4 | `spawn` | SubagentStart, SubagentStop, Stop, SessionEnd | Adds dispatch context; reports hand-back format; lists live background shells at Stop, stops them at SessionEnd |
| 5 | `quality` | SessionStart, PostToolUse, PostToolUseFailure, Stop | Plan backlog; immediate format+lint, generated-file, layer/filename, and link checks on edit; Stop format + `[[surface]]` reminders |
| 6 | `claims` | PreToolUse, PostToolUse, UserPromptSubmit | Reports file ownership overlaps, queued lanes, ended background dispatches and a session open in two processes |
| 7 | `mask` | PostToolUse, Stop | Masks secrets in tool output (`platform/redact`); trims oversized Bash output unless `CODEMODE` is on |

Each module has one section below (`## <name> module`).

## Stop hold (open items)

A task is complete only when its open items are (owner, 2026-12-16; every agent since 2026-12-25;
`rules/standing-requirements.md` 31). This is the one hold outside the `scan` gate, and like the gate it is set by the
engine, not by a module: `engine.Options.Holder` (`internal/hooks/hold`) is asked on every agent's `Stop`.

- **Ledger:** `state/open-items/<session>.json` (`internal/core/openitems`, `statefile.ReadOpenItems`), one per
  session. An item is `open`, `done`, `waiting` (needs the user) or `blocked`; only `open` holds.
- **Automatic capture:** the final reply's last line, `UNFIXED: a; b (waiting: <why>); c (blocked: <why>)`, is that
  reply's whole list. New names are added, a named item takes the state given, and an earlier reply's item the line no
  longer names is done; `UNFIXED: none` closes them all. A reply with no such line changes nothing. An agent's own to-do
  list is not read.
- **By hand:** `claude-code items list|add <text>|done <id>…|wait <id>… --reason <why>|block <id>… --reason <why>`.
  `--session` defaults to the one session id the environment names (`CLAUDE_CODE_SESSION_ID`, `CODEX_SESSION_ID`,
  `OPENCODE_SESSION_ID`, `ANTIGRAVITY_CONVERSATION_ID`).
- **Let through:** three holds in a row with an unchanged ledger, a read error or a holder panic (each with a notice), and
  a stop that background work will follow (Claude `background_tasks`, `fullyIdle: false`) or that was cut off
  (Antigravity `terminationReason` other than `NO_TOOL_CALL`).

| Agent | How the hold is answered | Where the final reply is read |
| --- | --- | --- |
| claude, codex | `{"decision":"block","reason":…}` | `last_assistant_message` |
| copilot | `{"decision":"block","reason":…}` | the last `assistant.message` in `transcript_path`, awaited up to 1 s |
| gemini | `{"decision":"continue","reason":…}` | the last `PLANNER_RESPONSE` in `transcriptPath` |
| opencode | the plugin sends the reason as the next prompt, as no hook can extend a turn; a dispatched session is not held, and one-shot `opencode run` exits first | `ctx.session.context` |

A Pi worker has no Stop event: its open items go back to the caller in its hand-back.

## Invocation and registration

- **Invocation:** `.hookd <Event>` with the agent's hook payload as JSON on stdin.
- **Listing:** `.hookd --events` prints every event some module declares, one per line: today `SessionStart`,
  `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `PostToolUseFailure`, `SubagentStart`, `SubagentStop`,
  `PreCompact`, `Stop`, `SessionEnd`, `InstructionsLoaded`.
- **Registration:** `claude-code install` seeds a new `settings.json` with one `.hookd <Event>` entry per listed
  event; in an existing one it adds the entries that are missing and removes `.hookd` entries for events no module
  declares, after a backup (`rules/settings-management.md`).
- **Catalog:** `.hookd --describe` prints `event.HookCatalog` (`schema` 1): per event, the modules in run order and
  `budget_ms`, the sum of their deadlines.
- **Always exits 0.** A malformed payload, a module error, a panic or a module past its deadline (500 ms each,
  `engine.DefaultTimeout`, or the module's own `Budget(event)` when above zero) is skipped, written to stderr as
  `.hookd: hook <module>: <error>` and recorded in telemetry; the remaining modules still run.
- **One JSON document on stdout**, written once at the end. A run with no effect prints `{}`.
- **No new restriction hooks.** No module can set a decision: a module returns one of four actions, `allow`,
  `rewrite`, `context`, `notify` (`internal/core/event`). The one verdict comes from the `scan` gate, which the engine
  asks first on `PreToolUse` and which is not a module ([scan.md](scan.md)); a deny skips the modules.

## Health checks and telemetry

- **Health:** `claude-code doctor hooks` runs four checks on top of the binary and stamp rows. `hook-wiring`
  (`event.HookCatalog.Wiring`) compares `settings.json` with the catalog: a declared event with no entry (`missing`), an
  entry that passes another event's name than its key (`mismatch`), an event no module declares (`undeclared`), an
  invalid `matcher`, and a `timeout` below `budget_ms`. `hook-probe` runs `.hookd` once per declared event on an empty
  config directory and checks exit 0, one JSON document and no `.hookd:` line on stderr, after a malformed payload as
  the control. `hook-errors` lists the module errors recorded since the installed binary was built. `hook-latency`
  names each module and event whose p95 since that build is over 50 ms (20 runs or more), with its p50, max and run
  count; it only reports.
- **At SessionStart** `.hookd` itself adds a `systemMessage` naming the wiring findings and the module errors of the
  last 24 h since its build, so a missing entry or a failing module shows in the next session, not days later.
- **Telemetry:** one row per module run (agent, elapsed ms, context bytes added, overrun, health word) in
  `state/telemetry/telemetry-YYYYMMDD.jsonl`. A failed run also keeps a `detail`: its error message with secrets
  scrubbed, on one line, at most 200 characters; `claude-code doctor hooks` prints the latest one per module.

## Other agents' hook files

`claude-code agents sync [--agent all|codex|copilot|gemini|opencode]` writes each agent's own hook file so its
interactive CLI runs `.hookd` too; `claude-code install` runs the same sync (`install.SyncAgentHooks`) for every agent
whose config directory exists. Each entry sets `CLAUDE_CODE_HOOK_AGENT=<agent>`, which picks the reply dialect
(`engine.RenderFor`).

| Agent | File | Sync owns | Events | Reply the agent uses |
| --- | --- | --- | --- | --- |
| codex | `~/.codex/hooks.json` | handlers that run `.hookd`; other handlers stay | SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, SubagentStart, SubagentStop, PreCompact, Stop, SessionEnd | Claude's document; a rewrite adds `permissionDecision: "allow"`, every `"deny"` carries a non-empty reason, no `updatedToolOutput` |
| copilot | `~/.copilot/hooks/claude-code-harness.json` | the whole file | codex's plus PostToolUseFailure; PascalCase keys, so copilot sends Claude's payload | `additionalContext` (folding `systemMessage` on SessionStart, UserPromptSubmit, PostToolUse, and PostToolUseFailure) |
| gemini | `~/.gemini/config/hooks.json` | the `claude-code` key | SessionStart, PreToolUse, PostToolUse, Stop | Antigravity's |
| opencode | `~/.config/opencode/plugins/claude-code-harness.js` | the whole file (`internal/assets/opencode/harness.js`) | a session's first prompt as SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure, PreCompact, Stop; for a child session SubagentStart and SubagentStop instead of SessionStart, UserPromptSubmit and Stop | session/prompt/tool context pushed onto `system` each model step, `updatedInput`, `updatedToolOutput`, deny, ask |

- An event is written only when `.hookd --events` lists it. A file that changes is first copied to
  `state/backups/settings/`; a current file is not written and reads `unchanged`.
- codex skips a new or changed hook until it is trusted. Launches through the harness (`claude-code codex`, a codex
  dispatch) pass `--dangerously-bypass-hook-trust`, which runs every enabled hook without that review (owner ruling,
  2026-12-08); a bare `codex` needs one visit to `/hooks` after a sync changes the file.
- `claude-code doctor agent-hooks` (part of `doctor hooks`) reports each file as current or out of date and names the
  sync command; it writes nothing.
- The `pi` runner has no hook file: a tools-on Pi leaf loads the driver's own extension
  (`internal/driver/pi/handback.go`), whose `tool_call` listener runs `.hookd PreToolUse` with
  `CLAUDE_CODE_HOOK_AGENT=pi` (a deny or ask verdict blocks the call with the gate's reason, `updatedInput` rewrites it)
  and whose `tool_result` listener runs `PostToolUse` or `PostToolUseFailure` (a masked result replaces the output and
  non-empty `PreToolUse`/`PostToolUse` hook context is appended to the tool result). The `handback` tool is not sent.

### Handoffs on each agent

Checked 2026-12-14 against codex-cli 0.174.0, GitHub Copilot CLI 1.0.126, agy 1.5.30, opencode v2.4.4 and pi 1.6.0.
Every `remember` handler is built with the session's `CLAUDE_CODE_HOOK_AGENT`, so loads and handoffs name the right agent.

| Agent | Writes a handoff at | Lease host (`hostPID`) | Lease lapses when | Provider in `for` |
| --- | --- | --- | --- | --- |
| claude | PreCompact, SessionEnd | the `claude` process (the hook's parent) | the process exits | from `state/launch/<session>.json` |
| codex | PreCompact, SessionEnd | the `codex` process, past the `sh -c` wrapper | the process exits | none recorded: agent match only |
| copilot | PreCompact, SessionEnd | the `copilot` process, past the `bash` wrapper | the process exits | none recorded: agent match only |
| gemini (agy) | none: agy fires no PreCompact or SessionEnd; an agent-written file is stamped | Antigravity's shared `language_server` | the host exits or the session has no prompt or stop for 2 h | none recorded: agent match only |
| opencode | PreCompact (plugin); no SessionEnd | the `opencode` process, shared by `opencode serve` | the host exits or the session has no prompt or stop for 2 h | none recorded: agent match only |
| pi (runner) | never: its extension runs only PreToolUse and PostToolUse | none: `CLAUDE_CODE_HOOK_AGENT=pi` maps to no agent, so a pi worker loads no handoff | n/a | n/a |

- A shared-host session stamps `state/memory/handoff-seen/<session>` at each UserPromptSubmit and Stop; its lease
  needs the host alive and that stamp under two hours old (`sharedHostIdle`).
- `hostPID` walks up from the hook's parent past `sh`, `bash`, `zsh`, `dash` and `fish`, since codex, copilot and agy
  run the hook command through a shell that exits when the hook does.
- An agy or opencode handoff ends by `claude-code memory handoff done`, a successor written by hand, or a lapsed
  lease; agy has no event that writes a successor.

## `rewrite` module (`internal/hooks/rewrite`)

On PreToolUse it rewrites Bash commands through `tools/shellwrap` ([rtk.md](rtk.md)) and replaces simple leading
`zsh -c` wrappers with `bash -c` (outside `CODEMODE` and `permission_mode: auto`). It also emits once-per-window
advisories for `zsh` invocations, standalone unpiped `cat`/`head`/`tail` reads of a single file (pointing to `Read`),
and fan-out `claude-code agents dispatch` calls missing `--pool databricks`.

It also sets the Bash `timeout` for a foreground `claude-code agents dispatch|wait --timeout D` call to
`min(sum of D + 10 s, 10 min)` when the call's own value is lower. A background call is left alone; under
`permission_mode: auto` the input is not changed and the value is given as context. Under that mode the command
rewrite is likewise given as context once per window, because an input change voids auto mode's review of the call.
In Claude Code the `codemode` mod can apply the same rewrite at `tool.call`, through `.hookd --compact-command` (a Bash
`PreToolUse` payload on stdin; prints the `rtk` form, or nothing). That change also comes after the review, so it is off
unless `CLAUDE_CODE_RTK_REWRITE=on` ([rtk.md](rtk.md)).

For `Agent` tool calls, it prefixes `description` with the resolved full served model id
(`<served-model-id>: <short task>`, e.g. `databricks-claude-sonnet-5-5: proxy cooldowns`), reading the session's
`ANTHROPIC_DEFAULT_{HAIKU,SONNET,OPUS}_MODEL` / `ANTHROPIC_MODEL` plus `agents/<name>.md` frontmatter (or thin-wrapper
target route defaults), upgrading bare Claude ids on Databricks sessions, and stripping redundant agent/tier prefixes.
Under `permission_mode: auto` it advises once per window via `additionalContext` instead of mutating `tool_input`; the
`dispatch-spawn` mod then shows the served id as a row under the subagent, from `.hookd --served-model` (an Agent
`PreToolUse` payload on stdin; prints the id the description lacks, or nothing).

With the `agent-routing` Jev opt-in, a `claude` or `general-purpose` call also asks Jev for a roster hint, for at most
350 ms. A question that fails or runs out of time rests the check for five minutes (`state/jev-roster.rest`).

## `guide` module (`internal/hooks/guide`)

`guide` offers a section at most once per context window (the session, or one subagent in it) and never one the host
loaded itself (`InstructionsLoaded`, resolving linked-worktree paths and recording the manifest `core` set at
`session_start` and `compact` without duplicating host-loaded rules at `SessionStart`). Codex, Copilot, Antigravity
and OpenCode send no such event but load every core rule too (`docs/reference/agents.md`), so `guide` records the core
set at their prompts. Every prompt keeps path and trigger matches in full. Word-only matches are pre-filtered at score
7 or more; when `guide` is opted into Jev (`claude-code gateway jev`), multi-hit lexical rows pass two-stage
progressive disclosure (400 ms budget, failing open to 160-character pointers). Previews name their source once in the
header. If the omitted-section list would displace every hit, the hits take precedence and the omitted IDs stay
eligible for later recall.
`claude-code index replay` compares these policies on recorded prompts. A worker subagent
gets one recall on its brief at `SubagentStart`, with section bodies; the vendor wrappers and `Explore` get none. With the
`subagent_dedup` reducer on (`claude-code review reducers on --features subagent_dedup`), a brief's own pointers stand
alone: a subagent gets no section whose file the brief cites, and a dispatched agent whose prompt is a brief gets no
section its `Recall:` index names (`dropBriefed`).

On `UserPromptSubmit` (including Antigravity's `PreInvocation`), `guide` expands up to four `@slice:<target>` and
`@impact:<target>` tokens outside code spans in-process against the read-only codegraph index
(`internal/hooks/guide/tokens.go`), in every agent. When an interactive prompt describes a multi-step command list or
parallelizable actions, `guide` also emits a short `<dag-execution>` advisory (`harness/dag#barrier-free`,
`internal/hooks/guide/dag.go`) pointing single agent work to `run_goroutines` and subagent work to `agents dispatch
--mode goroutines`.

A first-party Claude session is offloaded to the Databricks arm from the same module (`internal/hooks/guide/relay.go`,
owner, 2026-12-24). The session is first-party when `.hookd` runs for Claude Code with no `ANTHROPIC_BASE_URL` and no
`CLAUDE_CODE_DISPATCH_ID` (`firstParty`), and the arm counts as available while an OpenCode server and a Pi worker are
both up in `state/coworkers` (`pools`). Then a `medium` or `high` `<dag-execution>` block ends with one line that
sends edits, sweeps, research and review to `agents dispatch`, and at `SubagentStart` an in-context `claude` or
`general-purpose` worker gets a `<relay pool="databricks">` block in place of its guidance sections: dispatch the
brief unchanged, wait, hand back the result. A brief that says `in-context` gets no block. Both are advice: with the
pools down nothing is added, and the block's own fallback has the worker finish the task in the session when the
dispatch reports no route, fails or times out. A session launched with the model offload switch
(`docs/reference/providers.md` → Subscription-first billing, rule 9) has an `ANTHROPIC_BASE_URL`, so it gets neither:
its subagents already run on Databricks through the model aliases.

At `PreToolUse` it adds an `in-turn` hint after every two read-only lookups in a row (`Read`,
`Grep`, `Glob`, and Bash reads such as `rg`, `sed -n`, `cat`, `git status` or `claude-code graph`, after any leading
`cd <dir> &&`; a Bash call that chains commands with `&&`, `;` or a newline is already a batch and does not
count); a goroutine call (`run_goroutines`, `ctx_batch`, `run_script`, `agents dispatch`) resets the count,
and the hint only advises. A lookup sent beside others brings no
hint: the transcript shows its message sent several calls, or, when this call is not written there yet, an earlier call
still has no result. In interactive Claude Code sessions, the always-on `mods/dag-flow` mod watches `run_goroutines` and
`ctx_batch` to draw the goroutines in flight above the prompt and registers `/dag` and `/ultra-rotate`.

## `remember` module (`internal/hooks/remember`)

`remember` injects the memory index and recall, reindexes, captures and meditates (`docs/reference/memory.md`).
On `Stop` the Open-Jev capture question runs in a detached `.hookd Stop --detached` child, outside the hook's reply.
On `UserPromptSubmit` the Open-Jev injection screen runs the same way (`.hookd UserPromptSubmit --detached`); the hook
applies cached verdicts only (`docs/reference/memory.md`).
On `PreCompact` it also writes `plans/<repo>/handoffs/<date>-session-<id8>.md` (first prompt, edited files, the
session's commits, branch state, latest prompt, and any `ctxstore` indexed source pointers) and appends a row to
`state/memory/compactions.jsonl`; the next `SessionStart` of that session names the file. `SessionStart` also loads
the newest open handoff addressed to the session's agent (`CLAUDE_CODE_HOOK_AGENT`, empty is Claude) and repo whose loader
is gone, marks it offered, and surfaces a `systemMessage` telling the user the staged handoff will load and execute
with their next message; the session's first `UserPromptSubmit` turns the offer into a load line that leases the
handoff to the loader's process. A handoff whose last two loads lapsed is paused and yields only a notice. A compacted
session's next prompt retires its own handoff, and a hand-written handoff gets the header fields it lacks from the
writing session (`docs/reference/memory.md` → Handoff lifecycle).

On `SessionEnd` it writes a successor handoff when the session loaded one and then edited files or committed; the
successor names the loaded handoff in `continues` and supersedes it. A session that loaded nothing, or did no work,
writes none, and its load lapses with its process.

After a write
under `memory/reports/` it names the report sections the file lacks (`memo.Report.MissingIn`) as a notice.

## `spawn` module (`internal/hooks/spawn`)

At `SubagentStart`, `spawn` shows the leaf the hand-back JSON shape, marshalled from `subagents.Handback`, and names
the brief fields a prompt of 40 characters or more lacks (`subagents.BriefText.Brief().Missing`: goal, owns or
read-only, done check) as context. At `SubagentStop` it checks the hand-back's footer and JSON object, reading the
payload's `last_assistant_message` or, when the report went through the `SubagentHandback` tool, the subagent's own
transcript (`agent_transcript_path`); that event has no context channel, so its advisory is shown as a
`systemMessage`. When the supplied brief requests a done check, a completed hand-back listing `changes` without
verification also gets an advisory. A `files` list alone can describe inspection and does not trigger this notice.

`spawn` also keeps a session's background shells from outliving it (owner, 2026-12-14; `shells.go`). A tool shell is
a direct child of the session's `claude` process that runs the host's shell snapshot (`/shell-snapshots/snapshot-`)
in its own process group: a background Bash task or a Monitor; MCP servers and the host's own git calls are not. At
`Stop` it lists the ones still running (pid, uptime, command) as a `systemMessage`, so finished ones get stopped and
live watches are kept on purpose; it stops nothing. At `SessionEnd` it sends `SIGTERM` to each one's process group
(`proc.SignalGroup`) and logs it. A `.hookd` started from a tool shell, such as a `doctor hooks` probe, finds a tool
shell between itself and `claude` and acts on nothing. The process reads are kernel sysctls on macOS and one `ps`
read elsewhere (`proc.Snapshot`, 2 s cap).

## `quality` module (`internal/hooks/quality`)

`quality` keeps the files a session wrote in `state/quality/<session>.q/`, one row file per path, named by a hash of
the path (`{"schema":1,"path":...}`, written whole, so a later edit replaces it):

- After a write tool (`event.HookInput.IsWrite`), it resolves every path from `in.ToolPaths()` (including multi-file
  `patch` and `apply_patch` calls) and runs `analyze.PolishFilesFor` (1.5 s budget): built-in in-process formatting for
  `.go` (`go/format`) and `.md` (`mdsmith` under `.mdsmith.yml`), plus polyglot formatting matching OpenCode's 26
  built-in formatters when installed and project-eligible (`.py`/`.pyi` via `ruff`/`uv`/`black`, `.sh`/`.bash` via
  `shfmt`, `.rs` via `rustfmt`, `.zig`/`.zon` via `zig`, `.c`/`.cpp`/`.h` via `clang-format`, `.ex`/`.exs`/`.heex` via
  `mix`, `.kt`/`.kts` via `ktlint`, `.R` via R `air`, `.rb`/`.erb` via `rubocop`/`standardrb`/`htmlbeautifier`, `.dart`
  via `dart`, `.ml`/`.mli` via `ocamlformat`, `.tf`/`.tfvars` via `terraform`, `.tex` via `latexindent`, `.gleam` via
  `gleam`, `.nix` via `nixfmt`, `.php` via `pint`, `.hs` via `ormolu`, `.clj`/`.edn` via `cljfmt`, `.d` via `dfmt`,
  config-gated JS/TS/web/data via `oxfmt`/`biome`/`prettier`, and `.toml` via `taplo`). Under
  `CLAUDE_CODE_HOOK_AGENT=opencode`, external formatters OpenCode already ran natively are skipped while Go, `mdsmith`,
  `taplo`, and lint still run. It then reports up to 10 repo lint findings (Go quality caps, `bash -n`, `json.Valid`,
  `mdsmith`, `ruff`). Any file locked or past the 1.5 s budget is queued in `state/quality/<session>.q/`. The same pass
  emits report-only advisories when editing generated outputs (`docs/templates/*.md`, `scan.md`, `layers.md`,
  `MEMORY.md`, `table_gen.go`), violating Go filename/layer/local-blank-import rules against `layers.toml`, leaving a
  `rules/*.md` file out of `rules/manifest.json`, or breaking relative Markdown links.
- For Go and TypeScript test replacements, the first 128 KiB of complete edits are compared for fewer checks or
  additional skips. This is a prompt to inspect coverage, not a verdict. Whole-file writes have no before image.
- The same pass reports plan filing: a draft saved under the drafts directory, a misnamed plan, an index row with no
  file, and a finished plan it moved to the archive (`plans.go`; the one module that reports on a file after an edit).
- At `Stop` (deadline 10 s, formatters end 3 s earlier) it claims any queued rows by renaming each to `.taken-<pid>`,
  runs `analyze.FormatFiles` once per existing path, removes settled rows, drains `state/quality/<session>.s/` to
  remind of any touched `layers.toml` `[[surface]]` checks, and reports them in a `systemMessage`. Locked or
  deadline-cut rows stay queued for the next `Stop`; stale claims (> 60 s) are adopted.
- At `SessionStart` it archives every plan whose tasks are all ticked (`plan.ArchiveCompleted`) and reports the
  backlog (`plan.Backlog`): open tasks and active plans as a `systemMessage`, and the five oldest plans with their
  next open task as context, with the `plan tick` forms that close a task. It reports and never holds a session. A
  dispatched session (`CLAUDE_CODE_DISPATCH_ID` set) gets the archive notes only: the backlog is the host's to act on.
- On `PostToolUseFailure` of a Bash call whose error starts `Exit code 1` and whose last stage is `grep`, `rg` or
  `git grep`, it adds the note that exit 1 means no match.
- Missing external formatters/linters are silent no-ops (`mdsmith` absence is reported once per session).
- **Env-toggled `doc-sweep` hook (`CLAUDE_CODE_DOC_SWEEP`):** seeded to `on` in `settings.json` and the vault env
  (set `off`/`0` to disable, `on`/`1`/`scan` to run in-process `analyze.CheckComments` on edited non-test repo files at
  `PostToolUse` and emit a `Stop` reminder when violations remain, or `auto` in a top-level session to launch a
  detached `claude-code clean --doc-sweep` lane sweep at `Stop` for remaining dirty files; report-only / isolated
  worktree, never blocking).
- A note in the memory bank is neither linted nor formatted: it uses wikilinks and `remember` keeps it.

## `claims` module (`internal/hooks/claims`)

On PreToolUse, PostToolUse and UserPromptSubmit it reports file ownership overlaps and queued lanes as context
(`docs/reference/workflow.md` → Shared Checkout and Coordination), and unread peer messages for the agent.
Readers resume the append-only inbox at the last consumed byte under the writer lock. New sessions and legacy
rows use the full history so out-of-order timestamps and positional sequence numbers remain valid. A room's
`note` and `done` messages stay in the chatroom (owner, 2026-12-13); questions, answers and messages addressed to
the agent are sent. On PostToolUse and UserPromptSubmit of the main session (no `agent_id`) it tells the owner
session, once per record, to finish a run that could not be taken over: a takeover that ended `lost` or `failed`, or
a `lost` record with no `session_id` or whose takeover did not start (`<id>.takeover-failed`, written by the
sweep) (owner, 2026-12-13). It reads only records written since the session's last
scan (`state/claims/stranded-<session>`) and marks each notice with `state/dispatch/<id>.main`.

The same two events tell the main session, once per run, that a `--background` dispatch it started has ended, with the
status, any error and the `agents result <id>` to read. The proxy daemon leaves the notice when the run ends
(`coord.PostFinished`, `state/coord/finished/<session>/<id>.json`); `agents wait` and `agents result` in that session
clear it first, so a result already read is not announced.

The same two events also catch one conversation open in two processes, such as a session resumed in a second editor
while the first still runs. Each process holds a `session` claim on its session id (`state/coord/claims.jsonl`, keyed
`<pid>:<session>`, dropped when the process ends). When another live process holds the same session, each copy is told
once, naming the other's pid and start time, so the same work does not run twice. It never blocks. After its first
claim a process reads the claims again only when that file has changed since its last look
(`state/claims/session-<key>`).

## `mask` module (`internal/hooks/mask`)

On PostToolUse and Stop it masks secrets in tool output through `platform/redact` (`rules/credentials-proxy.md`). After
secret scrubbing on PostToolUse, it trims oversized Bash help invocations (`-h` excluding human-readable size tools like
`ls`/`du`/`df`, `--help`, `help <topic>`, unpiped) exceeding 40 lines or 2,048 bytes and appends one search hint
(`<cmd> | rg <flag>`). When the `output_compact` reducer is enabled, oversized Bash outputs are compacted to
head+diagnostics+tail and the full scrubbed text is spilled into `tools/ctxstore` (`<StateDir>/ctxstore/context.db`)
with a `ctx_search` pointer. The shell rule table sets how much is cut (nothing for a command it keeps raw, passing
lines only for `go test`). A line whose every step prints file or diff text (`cat`, `sed`, `head`, `tail`, `nl`, `awk`,
`git show`, `git diff`) stays whole: in eight days of transcripts 67% of cut file reads were read again within six calls,
against 28% of uncut ones, and each extra turn re-sends the whole context. The middle is cut only above 16 KiB
(`minCutBytes`) for the same reason, and an output whose spill fails is left whole ([ctxstore.md](ctxstore.md) → Hook spill).

## How results combine (`internal/hooks/engine`)

- Each module sees the tool input as rewritten by the modules before it; on a shared key the later module wins.
- Context text from all modules shares one 8192-byte budget (`DefaultPromptBudgetBytes`); earlier modules keep their
  bytes and later text is cut on a rune boundary and ends with `[hook context cut at the shared budget]`.
- `updatedInput` is emitted only on PreToolUse, `updatedToolOutput` only on PostToolUse, and `hookSpecificOutput` only
  for SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure and SubagentStart.
