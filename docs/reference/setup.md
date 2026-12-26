# Setup & Agent Reference

Concise setup, configuration map, and troubleshooting reference covering every agent, runner, editor, and daemon
managed by `claude-code`.

## Quickstart

Run one idempotent command to configure a fresh machine or repair an existing one:

```bash
make bootstrap
```

`make bootstrap` runs these steps in order (each is safe to re-run):

1. `make toolchain` — installs pinned Go and `tsc` under `~/.local` when missing.
2. `make setup-env` — appends `~/.claude/bin`, `~/.local/bin`, `~/.local/go/bin`, and `~/go/bin` to the login shell rc.
3. `make codesign-cert` — creates the macOS `claude-code-local` signing identity once per Mac (no-op elsewhere).
4. `make install` — compiles committed `HEAD` (uncommitted edits are left out; `make compile` builds the working
   tree) and installs `claude-code`, `.hookd`, `.rtkwrap`, and `rtk`; seeds `settings.json` when absent; syncs the
   codex, copilot, gemini and opencode hook files; rebuilds the instruction index; restarts the
   proxy if the binary changed.
5. `claude-code agents sync --replace` — links all harness skills into `~/.agents/skills/`, generates compact
   `~/.gemini/config/GEMINI.md` from [CLAUDE.md](../../CLAUDE.md) and syncs the same hook files (`--agent <name>` for one).
6. `claude-code configure theme --apply` — applies [theme/](../../theme/README.md) across OpenCode, Copilot, Gemini,
   and Ghostty (with automatic backups for `configure theme --revert`).
7. `make setup` — stages per-profile `[PROFILE] - DBX` tabs for
   [vscode/databricks-models](../../vscode/databricks-models/package.json), links it and
   [vscode/agents-view](../../vscode/agents-view/package.json) into existing VS Code extensions directories, and prunes
   stale version symlinks; then installs `~/.codex/packages/app-server-daemon/current/bin/codex` via OpenAI's daemon-only
   installer when `codex` is on `PATH` and starts the daemon. `DATABRICKS_ONLY=1` also pins routing and all five
   agents to Databricks (`claude-code configure databricks --only`).
8. `claude-code gateway proxy --start` — starts the loopback proxy daemon on `127.0.0.1:18765` if not already running.
   Every interactive launch runs it detached with `--warm <folder>`, so the session opens at once while the OpenCode
   servers and the folder's Pi workers (`warm_workers`) start behind it.
9. `claude-code doctor` and `claude-code configure models --check` — reports overall health, accounts, and routing.

For fast day-to-day rebuilds without re-running editor/daemon setup, use `make install` or `make build`. Both build
committed `HEAD`; commit first, or use `make compile` to build uncommitted edits into `bin/`.

## A new machine, set up like one you have

One command takes a machine with nothing but `git`, `make`, `curl` (and Homebrew on macOS) to the setup of another one:

```bash
curl -fsSL https://raw.githubusercontent.com/edotau/claude-code/main/bootstrap.sh | bash -s -- --apps --from <machine>
```

`<machine>` is an ssh name this machine reaches with a key (`ssh-copy-id <machine>` once). A re-run converges, so the
same command repairs a setup. Each part also works alone:

| Part | What it does |
| --- | --- |
| core (always) | checkout, Go toolchain, `PATH`, `make install`, `doctor` |
| `--apps` | `make deps`, then the missing agent CLIs (`claude`, `codex`, `copilot`, `agy`, `opencode`) and T3 Code; Homebrew on macOS, the vendors' installers or npm on Linux |
| `--from` secrets | the vault entries whose names match `CLAUDE_CODE_BOOTSTRAP_SECRETS` (default: Databricks service principals, `ANTHROPIC_API_KEY`, `TAVILY_API_KEY`) and are not here yet; Tailscale is not needed |
| `--from` providers | the Databricks and GitHub provider rows and `pool=databricks fallback=pool`, only where this machine has none |
| `--from` GitHub | `gh` sign-in for the account each GitHub profile names; the active `gh` account stays as it was |
| T3 Code | `claude-code configure t3 --apply` |

Secrets go from vault to vault, or keychain to keychain, over ssh; none is in the repository or printed. The run ends with
a list of what only you can do: each agent's own sign-in, your Databricks user sign-in (its refresh token is not copied,
because two machines rotating one token sign each other out), and anything that failed to install.

`claude-code configure t3` prints what T3 Code has against `internal/assets/t3/defaults.json`; `--apply` writes it through
T3's own server with a five-minute token that it revokes. Settings the file does not name are kept, and a provider whose
launcher is missing is skipped. T3 must be open for providers, tools and theme, and closed for fonts and layout.

## Other Claude Code Surfaces

A session the launcher does not start (desktop app, ssh, cloud) gets everything from `settings.json`: install writes
the frozen settings of the launch snapshot, the hooks and `env.CLAUDE_CODE_PLUGIN_DIRS` (the absolute path of the
mods folder) into it, since nothing sets the process environment there (`rules/settings-management.md` →
Seeding). On a machine with no checkout, [bootstrap.sh](../../bootstrap.sh) makes one in place and installs it:

```bash
curl -fsSL https://raw.githubusercontent.com/edotau/claude-code/main/bootstrap.sh | bash
```

It checks the repository out into the config directory (a file the repository also tracks is moved to
`state/backups/bootstrap/<time>/` first), then runs `make toolchain`, `make setup-env` and
`make install REPLACE=1 DEV_TOOLS=0`. A re-run fast-forwards a clean checkout and reinstalls. `CLAUDE_CODE_REPO` and
`CLAUDE_CODE_REF` name another source, `CLAUDE_CONFIG_DIR` another directory.

| Surface | Hooks | Mods | Setup |
| --- | --- | --- | --- |
| CLI and VS Code through `bin/claude` | `settings.json` | launcher sets `CLAUDE_CODE_PLUGIN_DIRS` | `make bootstrap` |
| A host that takes one binary path (T3 Code) | `settings.json` | launcher sets `CLAUDE_CODE_PLUGIN_DIRS` | Use `bin/host/claude` for native CLI flags. The separate `bin/claude-anthropic` and `bin/claude-databricks` launchers select a provider explicitly. |
| Desktop app, local session | `settings.json` | `env.CLAUDE_CODE_PLUGIN_DIRS` in `settings.json` | none beyond `make install` |
| Desktop app, ssh session | the remote host's `settings.json` | the same key there | `bootstrap.sh` on the remote host |
| Cloud session (claude.ai/code) | `settings.json` the setup script seeds | the same key, or the variable set on the cloud environment | `bootstrap.sh` as the environment's setup script |
| Other agent CLIs (codex, copilot, agy, opencode) | each agent's own hook file | none: only Claude Code loads `mods/`; the same tools come from the `harness` MCP server and the slash commands from `vendorcfg.harnessCommands` | written by `make install` where the agent's config directory exists |
| Interactive Pi | the harness extension, over the daemon's socket | the Pi halves of `mods/` (`mods/shared/pi_standalone.ts`), plus the slash commands as prompt templates | `make install` or `claude-code agents sync --agent pi` |

- **Existing `settings.json`:** install adds the keys and `env` entries it lacks and keeps every value set there.
- **A settings value wins over the process environment** (measured on Claude Code 2.1.346 with
  `claude plugin list --json`, which lists `harness-mods@inline`): with the key set, a caller's own
  `CLAUDE_CODE_PLUGIN_DIRS` is ignored, so load a mod under development with `claude --plugin-dir`.
- **Not carried to another machine:** the default model (`model` is never written to `settings.json`, so only a
  launcher session gets it), the machine fragment `state/settings/auto-mode.json`, the vault, `memory/` and `plans/`.
- **Cloud session (measured 2026-12-13, Claude Code on the web):** the setup script runs as `root` (`HOME=/root`,
  Linux x86_64) before Claude Code starts, and the session reads the VM's own `~/.claude/settings.json`: SessionStart,
  UserPromptSubmit and PreToolUse context arrived, `state/telemetry` recorded the session, `CLAUDE_CODE_PLUGIN_DIRS`
  was `/root/.claude/mods` and `claude plugin list` showed `harness-mods@inline`. The environment's allowed domains
  need `raw.githubusercontent.com` for the `curl` line; `CLAUDE_CODE_REMOTE=true` and
  `CLAUDE_CODE_ENTRYPOINT=remote` mark such a session. Whether a mod draws on the web surface was not checked.
- **Cloud session keys (measured 2026-12-13 with Tavily):** the vault stays on the owner's machine. A key goes in the
  environment's Network secrets (host, header name, prefix, value): a loopback proxy (`HTTPS_PROXY`) terminates TLS
  for that host and sets the header, with none sent and over a placeholder alike, and the VM never holds the value.
  The harness asks for a key before it sends (`internal/gateway/search.go` `NewWebSearcher`), so the environment's
  variables carry the key's name with a placeholder (`TAVILY_API_KEY=proxy-injected`; that panel is readable by
  anyone who uses the environment, so never a real key). `network websearch --provider tavily` then exits 0 with
  results; with the name unset it stops at "no search API key configured". A host outside the environment's allowed
  domains answers 403 at the proxy, which `network research` reports as a fetch error on that page.
- **Claude Science** chats document no hook or plugin surface.

## CLI entry points for external hosts

`make install` and `claude-code agents sync` create an executable under `~/.claude/bin/host/` for each supported CLI
they find. In [T3 Code provider settings](https://t3.codes/docs/install), use the absolute path as the provider's
**Binary path**. Leave the host in charge of session IDs, transport flags and process lifetime. Keep this directory
off your shell PATH. Selecting the executable is optional and does not change the terminal launchers.

| Executable | Behavior |
| --- | --- |
| `host/claude` | Passes host arguments after the harness option separator. Claude keeps `-p` for print mode and the launcher still applies its route and mods. |
| `host/codex` | Executes a leading `app-server` directly with the host's arguments and environment. |
| `host/codex-unified` | Runs Codex's `app-server` on native ChatGPT sign-in plus verified Databricks `responses` models (`databricks-gpt-*`) in one model list, routing `databricks-*` threads to the proxy and unprefixed models to ChatGPT. Written while Databricks has an enabled profile. |
| `host/opencode` | Executes a leading `serve` directly, preserving the host's address, port and credentials. |
| `host/pi` | Keeps RPC launches on the harness path for proxy routes and a fresh process token. |
| `host/databricks/codex` | Runs the host's `app-server` on the Databricks route: proxy model provider, model list from verified `reach.db` rows shown under their served names (`databricks-gpt-6-luna`), PID-bound proxy token. |
| `host/databricks/opencode` | Runs the host's `serve` on the Databricks route: each verified Databricks model is registered once on its native wire provider (named by served id) and merged into the host's `OPENCODE_CONFIG_CONTENT` alongside OpenCode's native providers; no `--standalone` or `--auto`. Needs OpenCode 2.5.1 or later. |
| `host/databricks/agy` | Runs the host's `acp` server on the Databricks route through `AGY_LLM_GATEWAY_*`, with the verified gateway model list and no per-session model flag. |
| `host/magnitude/qwen` | Runs Qwen Code's `--acp` server on the local Magnitude route through the proxy: `OPENAI_BASE_URL` is `/p/magnitude/v1`, the PID-bound token is `OPENAI_API_KEY`, `OPENAI_MODEL` is the route's model, and `QWEN_OAUTH` is unset. Written only while the magnitude provider has an enabled profile. |
| `host/copilot-<profile>` | Runs Copilot's `--acp` server directly on that GitHub profile (`COPILOT_GITHUB_TOKEN` from the profile's account, BYOK env unset, full served Copilot model list, no fixed `--model` flag). Written for each enabled `github` profile. |

All of them execute leading `--version`, `--help` and `-h` probes directly; the `databricks/` pair also runs
`app-server --help` and `acp --help` natively. Other calls go through the existing Go
launcher. The scripts remember the native executable found at sync time so GUI hosts can use a minimal PATH.
If a vendor installation moves, rerun `claude-code agents sync`. A missing target falls back to launcher discovery.
Sync writes `bin/pi` before `host/pi`, so a Pi upgrade reaches both scripts in one run. When a vendor CLI is no longer
found, sync removes the `host/` script it wrote and leaves files from other installations alone.
These entry points do not start a shared server or change the host's settings.

To use Databricks models in T3 Code without duplicate provider tabs, set the built-in **Codex** instance's **Binary
path** to `~/.claude/bin/host/codex-unified` (native ChatGPT plus `databricks-gpt-*` in one picker) and the built-in
**OpenCode** instance's **Binary path** to `~/.claude/bin/host/databricks/opencode` (native OpenCode providers plus each
verified Databricks model once on its native wire). If you prefer separate Databricks-only tabs, add a second instance
under Settings > Providers and set its **Binary path** to `~/.claude/bin/host/databricks/codex` or
`~/.claude/bin/host/databricks/opencode`. Antigravity is different: T3 fully checks only an `agy` it
finds on PATH and reports a custom binary as not installed, so leave its **Binary path** empty and add the
environment variable `CLAUDE_CODE_HOST_PROVIDER=databricks`. The launcher turns it into the `--provider databricks
--` prefix for `acp`, runs T3's `--version`, `acp --help` and `usage --json` checks natively, and drops the variable
before starting `agy`. Set its **Authentication method** to **Agent Platform (Vertex AI)**, leave **API key** empty,
fill **GCP project** and **GCP location** with placeholders such as `databricks-gateway` and `global`, and press
**Connect**. On the gateway `agy` returns no Google tier, so **Google account** sign-in never finishes, and any
Gemini key (`GEMINI_API_KEY`, `GOOGLE_API_KEY` or ACP `_meta.apiKey`) sends prompts to Google instead of the proxy.
The routed launch therefore drops both key variables and sets placeholder `GOOGLE_CLOUD_PROJECT` and
`GOOGLE_CLOUD_LOCATION`, which T3 strips from the environment it passes, so Agent Platform's authenticate passes. The
default instances keep running on each vendor's own login and model list. The `databricks/` folder is written only
while the Databricks provider has an enabled profile. OpenCode 2.4.4's `serve` registered no provider from inline or
file config, so the OpenCode entry point needs 2.5.1 or later.

To keep Google and Databricks models in one Antigravity tab, set `CLAUDE_CODE_HOST_PROVIDER=unified` on the built-in
instance and keep its **Google account** sign-in. The launcher (`internal/gateway/agy_unified.go`) then runs two
`agy acp` processes behind one connection, because a gateway makes a whole `agy` process ignore the Google sign-in.
Databricks models join the list as `databricks-gemini-*`. Picking a model from the other side closes the conversation
there and resumes it from the store both processes share, so its history carries over; `--process-per-session` keeps a
resumed one from reading an older copy in memory. Without a working Databricks route only the Google models are listed.

For Qwen Code on the local models, install it once (`npm install -g @qwen-code/qwen-code`) and rerun
`claude-code agents sync`. In T3, open Settings > Providers > Qwen Code, turn the instance on, set **Executable
override** to `~/.claude/bin/host/magnitude/qwen` and leave **Authentication method** empty. T3 keeps its own
`--acp --experimental-skills` arguments, and the picker lists the model Magnitude serves (`qwen4-35b-a3b`).

For GitHub Copilot pinned to a specific GitHub account, open Settings > Providers > GitHub Copilot in T3, keep **ACP
source** on **ACP Registry** (`github-copilot-cli`), and set **Executable override** to
`~/.claude/bin/host/copilot-<profile>` (for example `~/.claude/bin/host/copilot-aueric_boehcp`). T3 keeps its
`--acp --stdio` arguments, authenticates as that account via `COPILOT_GITHUB_TOKEN`, and shows the full served Copilot
model picker.

## Agent & Runner Map

`agent` means one of the five vendor CLIs; `pi` is a runner, never an agent.

- **Group 1 (family-locked):** `claude`, `codex`, `gemini` validate models in their own family on Databricks and widen
  unserved native models (for example `claude-fable-5-2` or `gemini-4-carbon-high`) back to their native provider.
- **Group 2 (open catalog):** `opencode`, `copilot`, and `pi` discover all validated `READY` chat endpoints and spread
  their preferred Databricks profile across distinct workspace hosts (`dev`, `prod`, `qa`) while keeping all profiles
  in the failover pool.

| Surface | Group | Config / Theme File | Launch Wire (Routed) | Notes |
| --- | --- | --- | --- | --- |
| `claude` | 1 | `~/.claude/settings.json` | `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_DEFAULT_*_MODEL` | Native Anthropic widening for unserved models |
| `codex` | 1 | `~/.codex/config.toml`, `~/.codex/hooks.json` | `-c model_provider=claude-code ...`, `OPENAI_API_KEY` | Requires app-server daemon (`make setup`) |
| `gemini` | 1 | `~/.gemini/config/GEMINI.md`, `~/.gemini/config/hooks.json`, `~/.gemini/settings.json` | `AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_WIRE_PROTOCOL`, `AGY_LLM_GATEWAY_MODELS`, `AGY_LLM_GATEWAY_API_KEY` | Runs `agy`; rules synced by `agents sync`, hooks by `make install` |
| `copilot` | 2 | `~/.copilot/settings.json`, `~/.copilot/hooks/claude-code-harness.json` | `COPILOT_PROVIDER_*`, `COPILOT_MODEL` | Open Databricks catalog; distinct workspace slot |
| `opencode` | 2 | `~/.config/opencode/cli.json`, `~/.config/opencode/themes/gemini-plum.json`, `~/.config/opencode/plugins/claude-code-harness.js` | `OPENCODE_CONFIG_CONTENT`, `OPENCODE_API_KEY` | `OPENCODE_CLI_CONFIG_CONTENT` fallback seeds theme only if `cli.json` omits it, keeping `/theme` editable |
| `pi` (runner) | 2 | `bin/pi` (canonical launcher) | RPC runner via `internal/driver/pi` | Reports the requested agent, never `pi` |

## Inspect canonical local setup

Run the deterministic checks before model-based smoke tests:

```bash
claude-code doctor agent-setup --all
claude-code agents sync --dry-run
claude-code doctor agent-hooks --all
```

`agent-setup` is read-only. It combines the existing instruction, MCP, hook and launcher renderers with checks for
the canonical harness and hook executables, vendor binaries, configuration directories, PATH precedence, host
entry-point targets and the Pi extension. It reports preserved foreign entry points as warnings. A missing config
directory also warns: a projection skipped because its destination does not exist is not evidence of conformance.
Codex's explicit `mcp_servers.harness.enabled = false` is reported without changing the owner's setting.
The check also runs in bare `doctor`, and `make install` reports it after applying the shared projections and
opening the context store for a non-destructive schema upgrade. Findings report drift without adding a launch gate.
MCP initialization includes the running build in `serverInfo.version` so fresh connections can identify their code.
The shared sync plan also reconciles `bin/claude`, so its terminal launcher is recreated or repaired alongside the
other vendor launchers instead of depending on a previously installed copy.

The report includes the drivers' declared runners and native ability switches, retaining their verification and
direct-only qualifiers. These are declarations, not new live capability measurements. Gemini's lack of a native
ability switch, Pi's runner role, and Qwen's Magnitude launch-only support are expected differences. Qwen's bare
vendor command is outside the harness PATH contract. Native management commands and host server passthroughs keep
their existing semantics; a bare launch still uses the first-party login unless routing was explicitly requested.

| Finding | Repair |
| --- | --- |
| Generated instructions, MCP configuration, hooks or launcher contents differ | Inspect `agents sync --dry-run`, then run `claude-code agents sync`. |
| Managed launcher contents match but execute permission is missing | `agents sync` now repairs the mode as well as contents. |
| PATH resolves a vendor binary before the canonical launcher | Put `~/.claude/bin` before vendor directories in that shell or host environment, then check again there. |
| Config root is absent, relative or a broken symlink | Repair the chosen vendor config directory or its environment override, then run sync. |
| A host entry point is foreign or disconnected | Review the host's configured executable and the reported target; sync preserves foreign host files. |
| The harness or hook binary is missing | Restore the committed installation with `make install` when the running dispatches and proxy are idle. |

`CODEX_HOME`, `COPILOT_HOME`, `OPENCODE_CONFIG_DIR`/`XDG_CONFIG_HOME`, `PI_CODING_AGENT_DIR`, and `GEMINI_CLI_HOME`
use the shared path resolvers. `GEMINI_CLI_HOME` is a home base: configuration lives below its `.gemini/` directory.
Gemini instructions, rules, subagents, MCP and CLI settings now use the same resolved root as its hooks. No second
unsynchronized default copy is written when that override is active.

The report covers the invoking process's PATH and generated files on this machine. It cannot certify GUI provider
selections, per-instance environment overrides, project-specific configuration, host-managed MCP servers, runtime
trust/enablement decisions, or already running sessions. Inspect a host's actual settings through its supported
management interface and use the entry points documented above. After an upgrade, reconnect or restart the affected
agent/MCP connection and inspect its fresh handshake and tool catalog: replacing a binary or adding a server does
not reload existing processes or cached tool schemas. Model inference and authentication are separate checks.

The Mac remains the setup source of truth and required local verification host. WSL has its own Linux executables,
paths, environment and generated files; periodic synchronization and WSL-specific checks remain separate. A healthy
Mac report makes no assertion about a remote or WSL session.

## Providers, Proxy & Vault

- **Secrets:** live only in `state/vault-v1.db` (`claude-code vault`) or a provider's `auth.command`, never in plain
  files, `settings.json`, commits, or logs.
- **Account binding:** every Databricks credential carries an atomic `{provider, profile, host_url, auth}` binding
  (`reach.AccountBinding`) verified before upstream calls so profiles and tokens cannot mix across workspaces.
- **Pools (`--pool`):** `auto` (all ready slots in tier), `native` (`anthropic`/`openai`/`google`), `hybrid`
  (`opencode`/`copilot`), `databricks` (`databricks` provider), and `claude` (Claude family on Anthropic/Databricks).
- **Loopback proxy:** runs on `127.0.0.1:18765` and routes `/p/<profile>/...` using short-lived session tokens.
- **macOS autostart:** `make install` runs `gateway proxy --autostart`, which writes and loads the LaunchAgent
  `~/Library/LaunchAgents/com.claude-code.proxy.plist` (`RunAtLoad`, no `KeepAlive`, no secrets). The proxy then runs
  in the login session, where the keychain is open, and every later start is `launchctl kickstart -k`, so an install
  over ssh restarts it there. An idle proxy is stopped before the agent loads; a busy one keeps running and the
  agent loads on the next install. `--restart --if-changed` leaves a proxy alone while it has calls in flight,
  leases or dispatches (`busy: ...; not replaced now`); `--restart` replaces it at once.
- **macOS over ssh:** where tmux is installed the same step loads `com.claude-code.desktop`, a tmux server in the login
  session. Launches and dispatches from an ssh login run in it, so Codex, Copilot, `gh` and `git push` find their
  sign-ins (`skills/tailscale/SKILL.md` → Working on a Mac over ssh). A change to it never ends a live session.

```bash
claude-code gateway proxy --status
claude-code gateway proxy --restart --if-changed
claude-code configure databricks
claude-code configure models --check
claude-code gateway resolve opencode --pool databricks
```

## Editor & Workspace Configs

- **VS Code extensions (`make setup`):**
  - [vscode/databricks-models](../../vscode/databricks-models/package.json) exposes validated Databricks serving
    endpoints in VS Code's chat model picker as per-profile `[PROFILE] - DBX` tabs with full served model IDs through
    the local proxy.
  - [vscode/agents-view](../../vscode/agents-view/package.json) renders live agent dispatches, usage (sidebar, status
    bar segment, and editor tab), and session views in VS Code.
  - Run `claude-code configure vscode` or `claude-code doctor vscode` to inspect linked extensions for broken symlinks,
    `.obsolete` flags, or missing `extensions.json` entries across VS Code editions; run
    `claude-code configure vscode --apply` to repair them atomically.
- **T3 Code terminal (macOS, optional):** T3 has no setting for copy on select or right-click paste. Try installing
  Hammerspoon (`brew install --cask hammerspoon`) with a script that sends Cmd+C after a selection and Cmd+V on a
  right-click; it needs the macOS Accessibility permission. Nothing in the harness depends on it.
- **Paired remote devices:** `claude-code remote devices --serve|--list|--revoke|--approve|--connect|--peers` exposes
  live dispatch status and remote `agents dashboard --tree|status|wait|chatroom|dispatch --peer <name>` over Tailscale.
- **Workspace settings:** `.vscode/settings.json` is local to each machine (gitignored); on the owner's it pins Python
  to ruff's `uv` interpreter (`~/.local/bin/python3`) and excludes runtime/state directories (`state/`, `projects/`,
  `session-env/`, `bin/`, `backups/`, etc.) from `gopls`, Pylance, Ruff, file watchers, and search.
- **Markdown linters:** [.mdsmith.yml](../../.mdsmith.yml), [.markdownlint.json](../../.markdownlint.json), and
  [.markdownlint-cli2.jsonc](../../.markdownlint-cli2.jsonc) enforce the shared 120-char rule for both VS Code
  extensions and `internal/tools/analyze/mdlint.go`.
- **Avoiding duplicate VS Code skills:** VS Code's built-in defaults read both `~/.agents/skills` and
  `~/.claude/skills`. Because `agents sync` links `~/.claude/skills/*` into `~/.agents/skills`, set
  `"chat.agentSkillsLocations": {"~/.claude/skills": false}` in VS Code User settings to load skills once.

## Verification & Quick Fixes

| Check / Symptom | Command |
| --- | --- |
| Full health check (paths, vault, credentials, proxy, prompts, remotes) | `claude-code doctor` |
| Verify Databricks accounts and Group 1/2 model discovery | `claude-code configure models --check` |
| Preview exact resolved route and profile without launching | `claude-code gateway resolve <agent> [--provider P] [--profile P]` |
| Repair missing Codex app-server daemon | `make setup` |
| Repair broken VS Code extension links, `.obsolete` flags, or `extensions.json` | `claude-code configure vscode --apply` |
| Re-apply OpenCode (`cli.json`), Copilot, Gemini, Ghostty themes | `claude-code configure theme --apply` |
| Resync skills, compact `~/.gemini/config/GEMINI.md` and agent hook files | `claude-code agents sync --replace` |
| Resync one agent's hook file | `claude-code agents sync --agent codex\|copilot\|gemini\|opencode` |
| Check agent hook files | `claude-code doctor agent-hooks` |
| Check Markdown against repo rules | `bin/mdsmith check <path>` |
| Pre-push lint and audit gate | `make lint` · `make audit` |
