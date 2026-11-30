# Hook details — full matrix cells

Mechanism detail for the ¶ rows of `rules/harness/hooks.md` → Event → hook matrix (the matrix keeps a synopsis of
each, and the guardrails an agent needs before acting).

The worktree, docs-plan, memory, secrets, watchdog and pi-guard cells: `hook-details-state.md`.

## safety-scan

Order and synopsis: `rules/harness/hooks.md`. Rules 1–3, 5 and 6 check Bash; rule 4 checks edits.
A leaf gets no exception. Its edit-tool write to a protected file is refused on codex, gemini, opencode, pi and copilot.

**Attribution footer.** `Co-Authored-By:` naming Claude, Anthropic, Codex, Copilot, Gemini, OpenCode or agy, or
`Generated with|by` one of them, blocks on every agent when it opens a line of a message: a commit, merge or tag
(`git commit|merge|tag`, `claude-code worktree commit`), or a PR (`gh pr create|edit` `--title`/`-t`, `--body`/`-b`,
`--body-file`/`-F`; `claude-code worktree pr create` `--title`, `--body-file`). It reads inline words (`-m`,
`--trailer`, `--body=`, `-bTEXT`), a literal `"$(cat <<'EOF' …)"` or `--body-file -` heredoc body, a message file that
exists (`-F`, `-t`, `--body-file`) and one the same command writes first (redirect, `tee`, an interpreter). A message a
substitution or variable builds at run time blocks when the command also names a footer. A footer named mid-subject
(`docs: forbid Co-Authored-By: Claude footers`) passes, as do `git log --grep`, `echo` of the phrase,
`gh pr comment` and a human co-author. It follows wrappers, `rtk`, `cd`, `git -C`, `bash -c` and `eval`; a command
nested past four levels blocks when its text holds a footer.

**Deny rules.** The live `~/.claude/settings.json` `permissions.deny` (the template's when it is unreadable) blocks a
command a `Bash(...)` rule covers, `sudo`/`doas` in command position when `Bash(sudo:*)` is denied (also inside
`bash -c`, `eval`, `ssh`, `xargs`, `find -exec`, a wrapper, a substitution, a printf fed to a shell or a script an
interpreter runs), and a Bash write (`sed -i`, redirect, `tee`, `cp`/`mv`) to, or `rm`/`mv`-away/`truncate` of, a file
an `Edit(...)` deny glob protects. An `rm`/`unlink`/`mv`-away of a literal path under a temp folder passes, never one
inside the config dir or home, through a symlink, `..` or glob, or beside `ln`/`truncate`. An interpreter script
(`python`, `node`, `perl`, `ruby`, `deno`, `bun`) naming a protected path beside a write call **asks** on Claude and
blocks on codex, copilot and agy; reads pass. Blocks name the allowed route and that the owner can run it with `!`.
A Go or other compiled program's own `exec.Command("sudo", …)` is out of the hook's reach.

**Deny glob semantics.** `//` absolute, `~/`, `/` = `~/.claude/`, `**/`, relative = cwd; no deny source besides
`settings.json` and its template.

**CLAUDE.md (rule 3) shapes.** A subagent is one with a payload `agent_id` or a dispatch id. The rule covers a file
named `CLAUDE.md` in any directory, or a symlink to one, case-folded where the filesystem folds case. Shapes: edit
tools, `apply_patch` (tool or shell), redirect (a `$NAME` target the command assigns the file), `tee`, `sed -i`,
`perl -i`, `cp`/`mv`/`install` (`-t DIR`), `ln` (source or link), `rm` and `git checkout|restore|rm|mv|clean`.
Claude's edit tools reach the rule through every harness launch's `--settings` layer (group `safety-claude-edit`).
A user-started Pi is main. A blocked leaf hands back the exact path and proposed edit; it does not apply it.

**Lint suppression (rule 4) markers and ask layout.** An Edit, Write, MultiEdit, NotebookEdit or `apply_patch` that
ADDS a line with a lint or type-check suppression marker (`noqa`, `type: ignore`, `pylint: disable`, `pyright: ignore`,
`eslint-disable`, `nolint`, `@ts-ignore`, `shellcheck disable`, Rust `allow`; one regexp table) is refused; lines
already in the old text or file never count. The main session's ask leads "refactor is the default; approve only if
the fix is disproportionate", then marker, file:line, the line and its reason (the comment after the marker or the
comment line above, else "no reason given"). Leaves reach it through `safety-claude-edit`; the main session needs the
owner's `settings.json` `safety-scan` matcher to name `Bash|Write|Edit|MultiEdit|NotebookEdit`.
Existing lines, Bash and `.md`/`.mdx` do not count. A denied agent returns the line and reason in `UNFIXED`.

**Whole-suite test run (rule 5) patterns.** Blocked: `go test ./...`, `<dir>/...`, `all` or a `$(…)` list;
`make test|audit|verify`; `pytest`/`tox` over nothing, directories or globs; `npm|pnpm|yarn|bun test`,
`run test*|vitest|jest`, `npx vitest|jest` over nothing or directories; `cargo|mvn|gradle test` unfiltered;
`worktree gate --run` without `--scope`, `worktree land --full-verify`. Narrowed runs pass: `go test -run '^TestName$'
./internal/<pkg>`, one package, `pytest file.py::test`, `-k`, `-t`, a test file, `cargo test name`.

Whole-suite runs block in agents and linked worktrees; main in the main checkout passes. Leaves still follow R16.

**Read-only review (rule 6).** `Mode: read-only review` in a dispatch brief blocks writes through edit tools or Bash,
including `git apply`, `git am` and `patch`; inspect-only forms such as `--check` pass.
`claude-code doctor probe [--agent <name>]` checks the gate (`internal/hooks/safety/safety.go`).

Invocation rules match a real invocation, never words in data: a `claude-code agents|memory|plan` brief,
an agent CLI prompt,
a heredoc fed to `cat > f`, `tee f` or a data command when no file runs in the same line, `grep`/`rg`/`sed` patterns
without `e`, `echo`/`printf` text not fed to a runner, `which`/`man`. A `printf`/`echo` piped into a shell, or whose
output runs (`eval "$(…)"`, `bash <(…)`, `xargs`, a file a later segment runs), is a command, judged on its decoded
text. An `apply_patch` call's patch text is not scanned; the rest of the command is. A command a Python script (stdin
heredoc or `-c`) launches from literal text, a shell string (`os.system`, `subprocess.*(…, shell=True)`) or an argv list
(`subprocess.run([…])`, `os.spawn*`, `os.exec*`) gets the verdict the same command gets in the shell; one built at run
time is not judged. `uv run`, `poetry run`, `pipx run`, `conda run` and `python -m` of one count as the interpreter they
run. A `#` after a `\`-newline continuation is mid-word (bash joins the lines) unless a blank precedes the `\`.
A `#` inside `${…}` or `$((…))` is word text (`${l%% #*}`), and one right after a subshell's `)` starts a comment.
A `>` or `<` inside `${…}` or `$((…))` is no redirect (`$((3>2))`).
A file the same command line writes from `echo`/`printf` (a redirect or `tee`) and then runs (`sh f`, `bash f`,
`zsh f`, `. f`, `source f`, `./f`) has its printed text, escapes and formats applied, and is judged as if run directly.
`cd -` returns to the previous directory, or to the starting directory when that one is unknown. A
`"$(cat <<'EOF' …)"` commit message blocks only on a footer at a line start, not one named mid-subject. The
write-path checks (this hook and docs-placement) read glued and fd redirects (`a>f`, `cp a f 2>&1`, `>|f`), keep a
subshell's `cd` inside it, and take `mv -t DIR`'s sources, not `DIR`, as moved away. `safety-scan` places a
command's relative operand (`..` included) in the session cwd under a Read deny, refusing a climbing one only after
a cd to an unknown dir. Blocks log to `claude-code doctor audit` by reason, pattern and session id, never the
command text.

A plain Python script fed on stdin (`python3 [-I…] - <<'EOF'`, `uv run python -`; quoted delimiter or a body with no
`$(…)`, not piped on, outside any other heredoc or quote, no later shell or interpreter run, and no `exec`/`eval`,
`os.system`/`popen`/`exec*`/`spawn*`, reflection or import outside a fixed stdlib list) skips the shell-word match
(`sudo`) in its body; the deny-rule write checks still scan it. In such a script a protected path named only in a `#`
comment or inside a multi-word string no longer triggers the interpreter-write ask, unless the script splits, strips or
slices strings; a one-word or f-string literal still does.

## rtk-rewrite

Rewrites a command via `rtk rewrite` (chains included; exit 0/3 with changed output) and runs the pinned `bin/rtk`
(else PATH); Claude rewrites in place in every permission mode, auto included, with no `permissionDecision`.
Codex and opencode (plugin, after the guards allow) run `rtk hook
<agent>` instead, never with `CODEMODE` on or only; the rewrite
is offered only when every Bash PreToolUse gate the agent runs (`safety-scan`, `docs-placement`,
`worktree-claim-check`; an unknown one stops it) allows both the raw and the rewritten command, any error runs the
command as typed, and copilot and agy are not hooked (agy judges its own rules on the rewritten text). On codex a
matching dispatch ask or allow rule means no rewrite, and so does any `*.rules` file in `$CODEX_HOME/rules`,
`/etc/codex/rules` or an absolute cwd ancestor's `.codex/rules` under which `codex execpolicy check` prompts on or
forbids a segment, or judges a raw segment and its rewrite differently (any error or timeout counts): codex matches
`.rules` prefixes, which `rtk <cmd>` no longer does. On opencode any bash permission other than allow-all (`"allow"`,
`{"*":"allow"}`) in `OPENCODE_PERMISSION` or `OPENCODE_CONFIG_CONTENT` (agent blocks too) means no rewrite; rtk reads
only the config files. Vetoes: already wrapped, any `git` in a linked worktree, any `git commit`, machine-readable flags
(`--porcelain`, `--json`), value subcommands (`rev-parse`), `go vet` and `go test` with `-v`/`-list` (rtk 1.1.0 reports
a failed vet as "No issues found" and drops `-v`/`-list` test output). Exact bytes: `rtk bypass <cmd>` (or the pinned
path when PATH resolves another rtk); `HARNESS_RTK_BIN` overrides. A bare `rtk hook claude` entry in settings is stale
and removed by hand or explicit `configure restore`.

- **Config:** `rtk make install` renders `config.toml` with telemetry off and `exclude_commands` for
  `go vet`, `go test -v`, `go test -list`.
- **Per agent:** claude/codex/opencode use the `rtk-rewrite` hook; copilot its SDK shell tool; pi PATH shims.
  agy (gemini) gets awareness text only. `claude-code doctor` shows one rtk row per agent.
- **Awareness (agy, in GEMINI.md):** prefix external programs, leave builtins bare; use `rtk bypass <cmd>` for
  exact output, `rtk recall <hash>` for elided output; skip rtk in code mode.
- **No `No hook installed` banner:** launches and harness rtk calls set `RTK_SUPPRESS_HOOK_WARNING=1` and
  `RTK_TELEMETRY_DISABLED=1`.

## docs-placement

Besides Write/Edit targets it checks `apply_patch` headers and Bash write targets. A new `*plan*.md` at a repo root or
in `docs/` is rewritten to the dated plans home (denied with the fix where the host cannot rewrite). A Claude first
write to a native plan draft that lacks only `# Plan:` or `## Tasks` is rewritten with a note; any other first write
lacking the `docs/templates/plan.md` headings is denied, listing them. A leaf's Bash block becomes allow + note.

## dispatch-effort

Gates type (a stale `pi` is rewritten to `coworker`, any brief); for a type with no `model:`
line (built-ins such as `Explore`, `general-purpose`) and no explicit model, pins model and effort from the task's tier
(effort only when neither the call nor the agent file sets one); claims
slots, recalls context and labels the row, for Codex-spawned children too. Recall rides `additionalContext`
as a context note so the brief prompt stays unchanged. A dispatched `agents ask` carries the same block for every agent
(`internal/agent/ask/memory.go`), except on `--retry`, `--job` or `--host`. The label is
the model the run resolves: a typed `--model`/`--profile` resolves as typed (a vendor CLI with no `--model` runs its
pin, else the model of the brief's task tier: a `Tier:` line, else the classifier, opus when the brief has no text;
`auto` ranks the row's served models; claude runs the brief's alias), an untyped external dispatch takes the route
ladder's first hop; a route that does not resolve offline leaves the description unlabelled with a note; print it with
`claude-code agents label <type> [--profile p] [--model m] --task FILE`. Every fix (type, label, pin) rides one
`updatedInput`, one note line each. Brief routing: `skills/subagent-workflows/SKILL.md` → Handoff contract.
Implementation: `internal/hooks/dispatchhook/effort.go`.
In auto mode a rewritten call costs one mechanical resend of the exact corrected input (the classifier refuses a
hook-modified input once)

## dispatch-failure · dispatch-workflow · dispatch-stop · dispatch-handback

`dispatch-handback` (PreToolUse on `SubagentHandback`, 15 s budget) runs the same two gates on a background leaf's
hand-back, which ends it before SubagentStop; the verbs below say hand-back or stop for that reason.

Retire the spawn's slots. `dispatch-stop` never holds a leaf's stop: a stop while a `job <id> started` its own
transcript printed is still running passes with a visible note naming that dispatch. An external-type leaf
(reachable through the type gate's fallback) whose tool results carry no `ask: ran on <agent> ·` line or `ran_on`
field is checked for a receipt.
Its job is an id its own `agents ask|result` call printed, else a record of that agent started
within 2 minutes after one of its ask calls. (1) Job running: a hand-back polls it every 25 ms for up to 13 s; one
still running then passes with a note naming `agents result <id>`, never a hold. Ended jobs pass with a
top-line note quoting the record's `ran on` line (fallback included), every finished job attached in dispatch order,
and, on a hand-back, the job's result appended to `message`: one summary line and its last message in full; an answer
the report already quotes is replaced by `(final answer already in the report above)`.
(2) No job: `SubagentStop` passes with `RELAY: status=self asked=<agent> ran=none` as context.
`SubagentHandback` refuses twice (`RELAY-BLOCK:`), asking the relay to run its baked `claude-code agents ask` line;
the third attempt delivers `RELAY: status=self` and `BLOCKED: asked agent <x> did not run`.
Unreadable transcripts fail open. A stop kills the leaf's leftover background shells (own task ids).

On Bash, `dispatch-workflow` (the synchronous entry, so the line reaches the model) gives a subagent of an external
type (`relayLeaf`; never a `claude` leaf or the main session) whose own `agents result` poll returned on an
ended job the context line `job <id> ended: hand back now with this result`, and marks jobs it read collected for the
stuck-leaf watchdog.

On a hand-back naming a plan task (dispatch `plan_task` or the brief's `Task:`), `dispatch-handback` runs the task's
`verify:` and the scoped gate on the leaf's owned dirty files within the budget and puts `verify <id>: …` lines, then a
`commit+tick: [cd <lane> && ]claude-code worktree commit --task '<id>' --plan <file> --type "<type>" <file ids>` line
for the main session, on top of the message; it never holds. A rejected shape prints `verify not run: shape` and leaves
only the scoped gate. For the `verify:` allowlist, see `VerifyShape` in `internal/dev/plans/waves.go`.

`dispatch-handback` prepends the note and receipt and appends the job result to the hand-back `message`. When a leaf
started several jobs, every finished job's answer is attached in dispatch order, each under its own receipt line,
including jobs that finished before the wait. Attribution: only ids the leaf's own `agents ask|result` call
printed count, never ids from listings, logs, files or the answer body, except one its own successful `agents
result|wait <id>` named whose record is this session's, started within 2 min after the leaf's ask, with that ask's
agent and a prompt holding its brief. With no such id it binds a record only when exactly one of this session's
records of the ask's agent has a prompt equal to the ask's whole task (parsed by `ask`'s own grammar, flags anywhere,
`--` ends them; a stdin task ties nothing) and launched within 2 min after it; otherwise the report passes with an
unattributed note naming the candidate ids, never held or refused. Every hold names `claude-code agents result -f <id>`
to run once (never a sleep).

On Bash, only in a subagent of an external type (`relayLeaf`; a `claude` leaf and the main session pass), it
refuses a poll of a finished job the leaf already handed back (`already reported: stop`) and a second follow poll of
one job while the first is in flight or backgrounded with a live writer (`one poller only`). That leaf's Bash is
limited to `claude-code` asks (never `worktree commit`: `a relay does not commit; the dispatched agent or the main
session commits`), commands the shared judge allows, `gofmt -l`, and `go build|vet|test`
(behind `rtk`, a bare `env`, `time [-p]`, `nice [-n N]` or `timeout [opts] N[smh]`) with `./` package patterns inside
the repo and a short flag list: `-args`, writing or program-running flags, any `go build` but `./...` or `-o
/dev/null`, and an inline or process `GOFLAGS`/`GOENV`/`GOWORK`/`GOBIN`/`GOCACHE`/`GOTOOLCHAIN` are refused (the relay
shell's own env is invisible to the hook).
