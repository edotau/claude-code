# theme/ — one look, every tool

One file per tool, holding only the settings that set its appearance. The theme step in `internal/ops/configure`
(`ThemePlan`, `ThemeApply`, `ThemeRevert`) merges each JSON file over that tool's own config, keeping every other key,
comment and key order, and copies whole-file sources over their target when the bytes differ. Every file it rewrites
is copied into a backups directory first, and `ThemeRevert` puts those copies back. A plan reads only, so it lists what
would change (`add`, `change`, `keep`, or `skip` with a reason); applying twice changes nothing the second time.

| File | Target | Contents |
| --- | --- | --- |
| `statusline.json` | read in place by `internal/platform/ansi`, so planned as `skip` | `gradient` names the ramp painted on help pages, table headers, the menu, the dashboard and the statusline model (`gemini` when unset or unknown; 24-bit, 256-colour, or plain cyan by terminal); color mode and powerline theme are kept as data |
| `palette.json` | none yet, same reason | `Sel` and `Border` slots that must win over the editor theme; kept as data, planned as `skip` |
| `opencode.json` | `cli.json` in opencode's config directory (`$OPENCODE_CONFIG_DIR`, else `$XDG_CONFIG_HOME/opencode`, else `~/.config/opencode`); also injected via `OPENCODE_CLI_CONFIG_CONTENT` at launch when `cli.json` has no theme | `theme` (`gemini-plum`) |
| `opencode-themes/gemini-plum.json` | `themes/gemini-plum.json` in that same directory | the custom theme file; opencode reads custom themes only from its own config directory |
| `copilot.json` | `settings.json` in the Copilot home (`$COPILOT_HOME`, else `~/.copilot`) | `theme` (`default` keeps the terminal background; `github` forces #0d1117) |
| `gemini.json` | `settings.json` in `.gemini` under `$GEMINI_CLI_HOME`, else the home directory | `theme` |
| `ghostty.conf` | `ghostty/config` under `$XDG_CONFIG_HOME`, else `~/.config` | the whole file: theme, colors, cursor, window padding, fonts, clipboard permissions |

Claude Code's own `"theme": "auto"` lives in its `settings.json`, not here. Codex's `appearanceTheme` is set from the
ChatGPT desktop app and is left alone. A JSON target is created only when its directory exists; a whole-file target is
created along with its directory. Edit a file here, apply, and every tool matches again.
