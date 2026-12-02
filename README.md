# claude-code

A harness for [Claude Code](https://docs.anthropic.com/en/docs/claude-code). This repository **is** `~/.claude`: one
Go binary, `claude-code`, plus the agents, commands, rules, skills and Workflow scripts every Claude Code session
loads.

What you get on top of a stock install:

- **Providers and a model proxy**: Anthropic, Databricks, OpenAI, GitHub Copilot, Google or a custom endpoint, with
  model aliases per profile and a loopback proxy that translates dialects and fails over on 429/5xx.
- **Agents**: run one-shot tasks on Claude, Codex, Gemini, OpenCode, Copilot or Pi (`claude-code agents ask`), or
  start their interactive CLIs through the same registry (`claude-code codex`). External work agents run carried,
  Pi as a plain ask; the one worker subagent is `claude`, and workflow stages run on `claude`.
- **Guards**: hooks that stop or ask about destructive commands, leaked secrets and staging files another agent
  holds (see [Safety](#safety)).
- **Memory and status line**: one memory bank shared by every workspace, and a status line showing provider, model,
  context use and git state.

![claude-code help menu](docs/images/cli-menu.svg)

## Install

Requires macOS or Linux (Windows through WSL), git, make, curl and Go (`make bootstrap` installs Go on a fresh box).

```bash
git clone https://github.com/edotau/claude-code ~/.claude
cd ~/.claude
make install        # builds bin/claude-code, links agent CLIs into bin/ (bin/claude is the harness launcher), seeds settings.json if it is missing
claude-code doctor  # checks binaries, providers, credentials and the proxy
```

`make install` never overwrites an existing `settings.json`; it only checks it is valid. It installs agent CLIs and
host tools that are missing (`FORCE=1` also updates present ones) and three pinned linters (`DEV_TOOLS=0` skips them),
plus the pinned `typos` spell checker for changed Markdown; it runs no root command, and it builds from the tree as it
is, uncommitted edits included. `claude-code install --dry-run` previews all of it. `claude-code configure restore`
resets `settings.json` to the template (a backup is written first). Deleting the clone leaves behind the agent CLIs
and host tools it installed, the files `agents sync` wrote into each agent CLI's home, the vault key in the OS
keyring and, on a Mac, the clipboard launch agent. Fresh machine and install options:
[`rules/harness/settings-management.md`](rules/harness/settings-management.md).

## Five-minute tour

```bash
claude-code configure                 # guided setup; reuses existing logins and prompts only for what is missing
claude-code vault set                 # store a credential in the encrypted vault (guided on a terminal)
claude-code anthropic --model opus    # Claude Code on Anthropic; also sonnet, haiku, fable
claude-code agents list               # which agent CLIs are installed
claude-code agents ask "Review this branch."                                 # spreads across ready tier slots (tools on)
claude-code agents ask --pool native "Design the migration."                 # Claude, GPT and Gemini only (hybrid pi/CLI)
claude-code agents ask --pool auto "Triage the logs."                        # every ready slot in the tier
claude-code agents ask --agent gemini --google-tools search "Latest Go API"  # pin one agent manually
claude-code memory search <terms>     # search the memory bank
```

Every verb takes `-h`; `claude-code -h` lists the menu.

## How the pieces fit

| Path | Holds |
| --- | --- |
| `cmd/claude-code/`, `internal/` | The binary; `internal/cli` is the command table, logic lives in each package |
| `internal/platform/settings/hookspec.go`, `internal/hooks/` | Hook declarations and their handlers |
| `agents/`, `commands/`, `workflows/` | Subagents, slash commands, Workflow scripts |
| `rules/`, `skills/` | Standards and gotchas Claude loads; on-demand how-to references |
| `state/vault.db` | The encrypted vault (untracked): secrets, pins, provider and agent overlays |
| `memory/` | The memory bank, a local-only git repo that is never pushed |
| `settings.json` | Yours: hand-edited, gitignored, one per machine |

The full map is `CLAUDE.md` → Where things live. State formats, backups, `container/` and `mods/`:
[`docs/reference/languages.md`](docs/reference/languages.md) → Go → Layout and placement.

## Agents and dispatch

`claude-code agents ask "<task>"` classifies the brief's tier (`fast` / `standard` / `deep`, via `routing.classifier`
default `["jev","fast"]`, keywords last) and rotates across every ready `(profile, model)` slot for that tier by
lowest live load then least-recently-picked (`pi` for proxy-routed profiles, native CLI for Anthropic and OAuth logins).
Pass `--pool <set>` (or `--overlay '{"pool":"..."}'`, default from `routing.pool` in `claude-code configure`, else
`claude`) to choose the model set: `claude` (Claude across Anthropic and Databricks) · `native` (Claude, GPT, Gemini) ·
`hybrid` (OpenCode, Copilot) · `auto` (every ready slot), or pass `--agent <name>` (`claude`, `codex`, `gemini`,
`opencode`, `copilot`, `pi`) to pin one agent while still rotating across its ready profiles. Tools
are on by default; `"tools":false` turns them off (enforcement differs per agent, see Safety). Batches, retries, remote
hosts and reviews: `claude-code agents ask -h` and [`rules/harness/agent.md`](rules/harness/agent.md). Examples:
[`skills/subagent-workflows/references/agent-verbs.md`](skills/subagent-workflows/references/agent-verbs.md).
In-session fan-out:
[`rules/harness/workflow-tree.md`](rules/harness/workflow-tree.md) → Workflow.

## Providers and credentials

A **provider** hosts an endpoint, a **profile** is an account on it, and a model alias (`opus`, `sonnet`) maps to a
model id per profile. Built-ins are in `internal/assets/providers/defaults.json`; `claude-code --profile <profile>`
selects a launch's profile and `claude-code vault ls providers` shows credential state. **The harness itself stores
secrets only in the encrypted vault (`claude-code vault set`)**, never in a plain file or `settings.json`; a provider
may read a credential you supply through `auth.command`, `auth.file` or the environment.
The vault key comes from the OS keyring, `HARNESS_VAULT_KEY` or `key_command`. Commands, file shape, naming and
routing: [`rules/harness/providers.md`](rules/harness/providers.md). Credential order and the Databricks menu sync:
[`rules/harness/credentials-proxy.md`](rules/harness/credentials-proxy.md).

## Safety

The guards are Claude Code hooks (`internal/hooks/safety/`, `internal/hooks/wthook/`) and a permission layer for the
other agent CLIs (`internal/agent/`). "Main" is the interactive session you drive; a "leaf" is a dispatched agent or
subagent. Per-hook matrix: [`rules/harness/hooks.md`](rules/harness/hooks.md).
For Git and commit-message rules, see [`rules/harness/workflow-tree.md`](rules/harness/workflow-tree.md).

| Situation | What happens | Applies to |
| --- | --- | --- |
| Force push to `main` or `master` | Blocked; push a branch and open a PR | main and leaves |
| `git add` or `commit` of a file another live session or agent has uncommitted edits in | Ask, or block for a leaf under `~/.claude` | main and leaves |
| `claude-code worktree commit` | Commits only the files you name (none: your own claimed files) and rolls the index back on failure; a leaf must name its files | main and leaves |
| A command that prints a token (`claude-code … --secret`, `gh auth token`) piped to `curl`, `nc` or `wget` | Blocked | main and leaves |
| `claude-code` verbs that print a credential (`vault get`, `resolve`, `gateway proxy --client-token`, `tailscale --token`) | Redacted (`<redacted: N bytes>`; to a pipe also exit 1) unless `--secret`; `--secret` runs in the main session only, leaves get credentials at launch | main, leaves |
| `claude-code vault get --key --secret` (the vault master key) | Ask in main; blocked in a leaf | main, leaves |
| `kubectl` or `oc` `exec`, `delete`, `oc rsh` on a production or unknown context | Ask in main; blocked in a leaf | main, leaves |
| `make audit`, `make install`, `make format` inside this repository | Blocked for a leaf; `make lint` stays open to all | leaves |
| `agents ask` overlay `"tools":false` or `"noTools":true` | Tools off: claude and opencode launch none, copilot rejects every request, codex keeps a read-only sandbox shell; gemini is only told not to use tools | dispatched agents |
| Unsetting or overriding the `HARNESS_DISPATCH_*` variables | Blocked, so a nested dispatch keeps its limits | leaves |
| Writing `settings.json` from Bash or a leaf | Blocked | main (Bash) and leaves |

Codex, Copilot, Gemini and OpenCode launched through `claude-code <agent>` also lose inherited `*_KEY`, `*_TOKEN`,
`*_SECRET` and `*_PASSWORD` variables.
`claude-code doctor scan`, `git` and `secrets` audit configs and history for leaked credentials.

**What the guards are not.** They read command text, so they catch mistakes and obvious misuse, not a determined
program that hides what it runs. For real isolation use the container image (`container/`) and the vendor sandboxes.
Codex, Copilot and Gemini have no "ask", so there an ask becomes a block; each agent's enforcement is in `hooks.md`.

## Design decisions

- **One Go binary, standard library first, no CLI framework**: a framework or per-tool scripts would add install
  steps and dependencies; the command table in `internal/cli` is small enough to read.
- **Hooks declared once in `internal/platform/settings/hookspec.go`**: each agent CLI would otherwise get its own
  hand-kept hook set; one table is rendered per agent; what each agent enforces is in `hooks.md`.
- **Guard logic is compiled in**: only the hook wiring and the protected-path list sit in `settings.json`, which a
  dispatched agent may not write, so it cannot edit its own limits away.
- **One shared checkout with file claims**: a worktree per agent would split state and merges; claims warn on an edit
  and stop staging of a file a peer holds, and worktrees stay opt-in.
- **`worktree commit` takes named files and restores the index on failure**: `git add -A` and a bare commit sweep up
  peers' edits and can leave a half-staged index.
- **The harness stores secrets only in the encrypted vault, injected into the environment at launch**: dotenv files and
  `settings.json` env are plain text that leaks into git and logs.
- **One memory store for every workspace**: a bank per repository fragments what you learned. At session start hooks
  inject the catalog pointer and the active context; on each prompt, matching notes.
- **Models by alias, plus GPT family names**: ids go stale. `opus` follows the table, a family name such as `sol`
  resolves to the newest version in the list the harness keeps for that row, else a built-in default, and a concrete
  id pins one.
- **`make format` fixes and `make lint` only checks**: a checker that edits files races with parallel agents, so only
  the main session fixes and any agent can lint.
- **Gates fix what is deterministic where a fix cannot stall the run, and block only when code cannot decide**: a
  rewrite stalls auto mode, so there the rtk hook blocks with the form to run instead.
- **Tests check behavior through seams and do no DNS lookups** (`internal/platform/nonet`): live calls make tests slow,
  flaky and dependent on credentials.
- **CI is off; `make audit` is the gate before a push**: it runs the same checks locally at no cost.

## Development

```bash
go test ./internal/<pkg>   # while developing: only the package you touched
make lint                  # checks only, edits no tracked file; any agent may run it
make format                # fixes go, yaml, markdown, settings and memory banks; main session only
make test                  # fast tier (go test -short)
make audit                 # everything, including the pre-ship tests; run before every push (main session)
```

`git push` runs no gate and CI is off. `settings.json` is yours; see
[`rules/harness/settings-management.md`](rules/harness/settings-management.md). `make help` lists the main targets.

## License

MIT, see [`LICENSE`](LICENSE).
