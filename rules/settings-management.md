---
scope: harness
when: editing settings.json, install, or agentconfig projections
paths:
  - "internal/platform/settings/**"
  - "internal/routing/agentconfig/*.go"
  - "**/settings.json"
---
# Settings Management

Ownership and reset: `CLAUDE.md` hard rule 1.
Web search and browsers, MCP, corporate CA (`network pki`), clipboard over SSH: `docs/reference/network.md`.
Its rules that hold everywhere: never remove or rotate an MCP server without owner confirmation; `claude-code clean`
never touches credentials, settings or memory; overlays refuse `SSL_CERT_FILE`, `SSL_CERT_DIR` and
`NODE_EXTRA_CA_CERTS`; a failed or dead tunnel fails the request and never connects directly.

`configure fmt` sorts keys to schemastore order, env keys and permission lists; other lists and values stay intact.
It keeps a backup in `state/harness/backups/`; `configure fmt --check --out <file>` stays strict.

Every Claude launch removes the top-level `model` line that `/model` and `--model` save there (the launch sets the
model itself): only that line is cut, with no backup; a `model` value spread over several lines is left alone.

- Vault env: `claude-code vault set env NAME VALUE`, `vault rm env NAME`, `vault ls env`.
  Replacements ask; `--yes` skips the ask and is required headless.
- Owner-run reset: `claude-code configure restore`, with a timestamped backup first; no check/dry-run mode.
  `--agent all` or `--agent X` renders only agent configs.
- `rtk make bootstrap`: install Go without sudo, harness, completion, then configure; `CHECK=1` checks instead.
- `rtk make install` installs missing agent CLIs/Tailscale; `FORCE=1` also updates present ones, `TOOLS=copilot,codex`
  selects, then doctor runs. `claude-code install --tools[=<name>] [--force]` does the tool work without doctor.
- Vendor installers scrub credentials, install under `~/.local/bin` and link `bin/<agent>`; verify version or route.
  Pinned gate tools install by default; `DEV_TOOLS=0` skips them.
- Existing `~/.claude`: back up user data and resolve collisions manually before installing a checkout;
  never overwrite credentials or user files. Use `make bootstrap` for a fresh checkout.
- `claude-code configure` reuses env, vault and CLI logins and asks only for missing values.
- `configure vscode [--check|--dry-run]` merges the settings and keybindings templates (`internal/assets/ui/vscode/`)
  into VS Code, with backups.
- Status line: it shows provider/profile, model, context, git and weekly/token limits.
  `~/.claude/state/statusline/config.json` controls `segments`: false disables a key.
  Default off: proxy, duration, session. Other keys: path, model, provider, context, limits, total, git, velocity.

## Where settings come from

- A missing file is seeded from `internal/assets/settings/template.json` and `internal/platform/settings/hookspec.go`.
  Install only validates an existing file; hook changes reach it by hand edit or explicit restore.
  Exception (owner, 2026-11-29): a proxied launch removes a Fable `advisorModel` when no advisor source is
  configured (backup kept).
- `make install` compiles first; a bare `claude-code install` needs `make compile` (`bin/.hookd`). `bin/claude-code`
  and `bin/.hookd` share `bin/.build-stamp`; a mismatch hands hooks to `bin/claude-code`.
- Launch `--settings` fills missing template env keys and missing top-level keys whole; an existing key always wins.
- `modelSettings` (effort, max effort, auto-compact window) comes from `models.ModelSettings` at launch,
  keyed by session Claude model ids, never from `settings.json`.
- Host tools: `internal/agent/tools/deps.go`. Install runs `install --tools` (absent tools only) using go/npm/uv/pipx,
  then brew as fallback. No root commands; apt is a hint. Skips/failures do not fail install; doctor reports each tool.
  git/go/make/curl are report-only.
- Add the async Bash PostToolUse entry by hand only after installing the supporting binary; keep Bash in the sync
  matcher for dispatch hand-back. Bash plan ticks and claims need the async entry:

  ```json
  {"matcher": "Bash", "hooks": [{"type": "command", "async": true, "timeout": 15,
    "command": "$HOME/.claude/bin/.hookd PostToolUse --async"}]}
  ```

- Derive paths from `CLAUDE_CONFIG_DIR`/`CLAUDE_PROJECT_DIR`, never machine paths.
- Check new fields against `internal/assets/settings/claude-code-settings.schema.json`
  (<https://www.schemastore.org/claude-code-settings.json>).
- Vendor CLI configs have no edit guard; change them only for the task.
- Permission additions, `/fewer-permission-prompts` included: R13.

## Fullscreen mouse settings (change together)

Wheel scrolling and selection are decided by four keys read as one set; changing one alone flips the others' effect.
Source: <https://code.claude.com/docs/en/fullscreen> → Keep native text selection, Mouse wheel scrolling.

| Key | Where |
| --- | --- |
| `tui` (`fullscreen`) | `~/.claude/settings.json` |
| `CLAUDE_CODE_DISABLE_MOUSE`, `CLAUDE_CODE_DISABLE_MOUSE_CLICKS`, `CLAUDE_CODE_SCROLL_SPEED` | its `env` block |
| `terminal.integrated.macOptionClickForcesSelection`, `copyOnSelection`, `mouseWheelScrollSensitivity` | VS Code user settings, merged by `claude-code configure vscode` |

| `env` in fullscreen | Wheel scrolls the conversation | Plain drag | Terminal's own highlight |
| --- | --- | --- | --- |
| neither variable | yes | Claude Code's selection, copies on release | Option-drag (macOS), Shift-drag |
| `CLAUDE_CODE_DISABLE_MOUSE_CLICKS=1` | yes | nothing | Option-drag (macOS), Shift-drag |
| `CLAUDE_CODE_DISABLE_MOUSE=1` (wins over the other) | no; VS Code sends the wheel as Up/Down keys | terminal's | plain drag |

- No set gives wheel scrolling and the terminal's highlight on a plain drag: the wheel needs mouse capture, and
  capture hands a plain drag to Claude Code.
- Option-drag needs `macOptionClickForcesSelection: true`. `mouseWheelScrollSensitivity` scales the wheel before
  Claude Code sees it, so `0` stops fullscreen wheel scrolling (owner, 2026-11-30; template `2`);
  `CLAUDE_CODE_SCROLL_SPEED` sets the wheel distance and only applies while the mouse is captured.
- A new session reads the set at launch; a running one keeps its own.

## Worktree render

cwd does not isolate writes. Reset only this checkout with
`CLAUDE_CONFIG_DIR="$PWD" claude-code configure restore --out "$PWD/settings.json"`.
A non-default config dir skips agent renders; explicit `--agent` targets live agent homes and cannot combine with
`--out`. Unoverridden `make install` still installs into the live harness.
