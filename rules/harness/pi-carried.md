---
when: working on Pi runner, carried asks, or coworker code mode
paths:
  - "internal/driver/pi/**"
  - "internal/assets/pi/**"
  - "internal/agent/pi*.go"
  - "internal/agent/localhop*.go"
  - "internal/agent/ask/carry*.go"
  - "internal/agent/tools/pinode*.go"
---
# Pi and carried asks

The Pi runner and carried asks: isolation, wires, runner hops, packages and `--carry`. Dispatch, overlay and the
other agent CLIs: `agent.md`.

## Pi

Pi (`@earendil-works/pi-coding-agent`, pinned 1.6.0, Node 22.19+) runs on a Databricks profile through the proxy with
no login of its own: `agents ask --overlay '{"agent":"pi"}'`; the default leaf per R20, write work included. `make` and
live checks stay with the main session.

- **Isolation:** a private agent dir under the harness state dir (nothing in `~/.pi`); `--no-context-files
  --no-mcp --no-approve --no-extensions --no-skills --no-prompt-templates --no-themes`, so a Pi brief must stand
  alone: no CLAUDE.md, skills or MCP. Pi answers a fan-out brief through its `handback` tool, whose schema is generated
  from Go (`skills/subagent-workflows/references/prompts.md` → Handoff contract details). Pi has no permission
  prompts or sandbox; hook overrides are not inherited.
- **Tools:** read, bash, edit, write, grep, find, ls through the guard extension, which calls `hook PreToolUse
  --pi-guard` (`rules/harness/hooks.md` → Pi · plugin). A missing guard or wrong Pi version fails closed. An
  overlay `set` naming Pi's agent dir or a harness-owned name is refused. Only menu ids run or enter auto.
- **Typed actions:** the guard also registers `gate` and `handback`; the model picks the action and arguments and
  Go builds the command. A typed hand-back (status, summary, unfixed) becomes the run's answer.
- **Success:** the exit code proves nothing: require `agent_settled`, last stop reason `stop` and no open tool call.
  Length, abort, unsettled tool use and cut streams fail.
- **Wires** (`internal/driver/pi/config.go`, `pickWire`): Claude → Anthropic; Responses-capable non-Claude,
  non-Grok → Responses; the rest → chat. `effort` maps to `--thinking`. `"endpoint":"direct"` is refused; Pi has no
  interactive launch.
- **Runner:** a roster agent's first hop on its own Databricks route is Pi with that agent's resolved model, then
  its own CLI (`internal/agent/pirunner.go`, `piRunnerHops`). `runner: cli`, model auto, resumed sessions and
  `native: true` keep the own CLI; `--carry`, `host`, `--user`, a vendor session or budget, or `endpoint: direct`
  remove Pi hops. Plain `agent: pi` tries Pi on the workspace, sibling workspaces with the same model, then Claude;
  leaving Databricks needs typed `fallback: all`. Own-login routes (Anthropic, Copilot, Google) are unchanged.
  Rows and docs name the asked agent; Pi is "the pi runner".
- **Local last hop:** after hosted hops fail before answering, one local Qwen hop may run (`magnitude`/`local`,
  `ranks.json` `local.stage: last`, `internal/agent/localhop.go`), one slot, tiers fast and standard only. Fallback
  none, a typed model, native/host/`--user`, a fence, security briefs or a prompt over `local.max_prompt` bar it.
  Fable on Databricks is refused, never replaced by Opus.
- **rtk wrapping:** on for every Pi launch except code mode: stand-ins under `state/harness/rtkwrap/bin` run `rtk
  <cmd>` only when stdout is a pipe and Pi's own tool shell ran the command; any failure runs the real binary.
  Decisions log to `state/harness/rtkwrap/decisions.jsonl`. Windows has no shims. Other agents: `rtk.md`.
- **Code mode:** precedence and rtk-off: `rules/standards/rtk.md` → Code mode. Pi loads `builtin:codemode` (scripts
  call the guard's tools in a sandbox; `only` routes every tool through scripts); claude takes `on` only on the direct
  Anthropic route, opencode takes `on`; others run with it off and print `codemode: off for <agent> (<reason>)`.
  `"agent":"coworker"` is `"agent":"pi","codemode":"on"`, for read-heavy fan-out, not single reads or edits.
- **Packages:** the owner pins an exact list: `claude-code configure agents pi packages=<spec>[,…]` where a spec is
  `npm:[@scope/]name@<x.y.z>`, `git:<host>/<owner>/<repo>@<40-hex commit>` or a local path. They install
  credential-free into `state/harness/pi/packages`. A package that ships code is refused unless its exact spec is
  in `packages_approved`; a new version needs a new approval. Only the owner's own session sets either key. A
  package cannot replace a guarded tool and its own tools are blocked. `claude-code clean` (target `pi-packages`)
  removes unlisted slots. **Risk:** approved extension code runs unsandboxed with the user's privileges, outside the
  guard, and local paths are not hashed, so later changes to approved code load unchecked.
- `doctor` rows: `pi route`, `tool pi`, `pi packages`.

## Carried asks

`agents ask --carry --overlay '{"agent":"<a>"}' [ask flags] -- "<task>"` runs the inner ask with identical task
bytes and streams its output, with no model call of its own on success.

- Only codex, copilot, gemini and opencode carry. Refused: pi, claude, personas, `--live`, `--batch`, `--loop`,
  `--loop-resume`, `--waves`, `--retry`, overlay `host`, `--dry-run`, `--env`, `--overlay -`.
- A cutoff (deadline, stall, idle, auth-retry) hands the task and the last 16 KiB of output to Pi to continue; the
  record carries `takeover_of` and the receipt `ask: finished by pi (<model>)`. A typed model plus fallback none
  refuses takeover.
- Long runs: `--background`, then `agents result -f <id>`; `--events` streams child and takeover events.
- A carried child has a direct call's depth, inherits caps and the carrier's fence, and adds no route. Name the
  route in a carried command; do not lean on Pi's Databricks default there.
- Each shell layer wraps only its own commands: carried PATH excludes Pi's shims.
