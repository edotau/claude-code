---
scope: harness
paths:
  - "internal/ops/install/**"
  - "internal/ops/configure/**"
  - "internal/tools/vendorcfg/vscode/**"
  - "internal/tools/vendorcfg/desktop/**"
  - "internal/cli/install.go"
  - "internal/cli/configure.go"
  - "Makefile"
---

# Settings Management

`settings.json` belongs to the owner. The harness creates it, may reformat or back it up when asked, and on its own
adds only what the file lacks (the hook binary's entries, the frozen settings, the user keys) in the schema's key
order; it never changes a value set there (owner rulings, 2026-12-07 and 2026-12-13). Editor and desktop configs are
changed only as a plan the caller applies and can revert. Overlays for harness defaults live in the vault, not in
`settings.json`.

## Seeding (`claude-code install`, `internal/ops/install`)

```bash
claude-code install [--dry-run] [--bin-dir D] [--replace] [--root R] [--config-dir C] [--codesign ID]
  [--link PATH=TARGET]... [--links-only] [--format text|json]
```

- Builds `claude-code`, `.hookd` and `.rtkwrap` into `--bin-dir`, then the settings step, then links. `--dry-run`
  prints the plan and changes nothing.
- **Committed code only (owner, 2026-12-13):** the build reads a private clone of the root's `HEAD`, made for the
  run and removed after it, never the working tree, so uncommitted edits in a checkout several sessions share
  neither reach the installed binaries nor fail the build. The version carries no `-dirty`; a root without git is
  built as it is. `make compile` still builds the working tree into `bin/`.
- **A new `settings.json` holds everything a session needs (owner, 2026-12-13):** the frozen settings
  (`vendorcfg.ClaudeLayers`: `settings/template.json` with the machine fragment over it), the user keys
  (`settings/user.json`), one hook entry per event the installed `.hookd --events` prints (each runs
  `.hookd <Event>`), the status line (`claude-code statusline`) and, where `<config dir>/mods` holds the plugin,
  its absolute path in `env.CLAUDE_CODE_PLUGIN_DIRS` (`SeedDocument`). A session the launcher does not start
  (desktop app, ssh, cloud) then has the same settings, hooks and mods (`docs/reference/setup.md` → Other Claude Code
  Surfaces). Paths under home are written as `$HOME/...`.
- **Key order:** top-level keys follow the order the settings schema lists them
  (`internal/assets/settings/order.json`, the `properties` of `json.schemastore.org/claude-code-settings.json`); a
  key the schema lacks comes after them.
- **`model` is never written:** the `/model` picker saves its pick in the user file, for every session on the
  machine, so the default model stays in the launch snapshot alone.
- **An existing file gets what it lacks** (`reconcileHooks`, `reconcileLayers`): a missing top-level key or `env`
  entry is added with the seed's value and the keys are put in schema order; a value set there stays, differing
  from the template or not. An event `.hookd --events` lists and the file lacks gets a seed-form entry, and a
  `.hookd` entry for an event no module declares is removed with any group or event key it leaves empty; foreign
  commands in the same group stay. The old file is copied to `state/backups/settings/` first and the step reads
  `replaced  hook entries added: ...; settings added: ...`.
- **Already configured is a skip:** with nothing to add or remove the step is `kept` and no backup is written.
  `--dry-run` shows `keep ... will fix: ...`. A file whose layout the writer cannot reproduce byte for byte (one
  line, CRLF) is left alone and the findings are listed; `claude-code configure fmt` gives it a layout that works.
  Entries under a wrong key, matchers and timeouts are reported by `doctor hooks`, never edited.
- **Plugins:** after settings, one step per plugin the template's `enabledPlugins` turns on (`gopls-lsp`,
  `clangd-lsp`): a plugin native `claude plugin list` lacks is installed at user scope, else `unchanged`; the
  `enabledPlugins` entry stays in `settings.json`. A language server command missing from `PATH` (`gopls`,
  `clangd`) is listed as open. clangd runs `--background-index` and indexes only files in a project's
  `compile_commands.json` (`cmake -DCMAKE_EXPORT_COMPILE_COMMANDS=ON`, or `bear -- make`), writing
  `.cache/clangd/index/` under the project root.
- After settings, two index steps run: `memory` (`memory.db` and `MEMORY.md`; a missing `memory/` is created empty)
  and `guidance` (`guidance.db`). Each reports `unchanged` when current; a failure is reported and the links still run.
- **Other agents' hook files** (codex, copilot, gemini, opencode) are synced after the indexes when the agent's
  config directory exists; `claude-code agents sync --agent <name>` runs one alone (`docs/reference/hooks.md`).
- `make install` compiles, then runs `claude-code install` with `INSTALL_DIR` and `CONFIG_DIR` (both default to
  the checkout), so it seeds `settings.json` there when none exists and adds to an existing one what it lacks.

## Launch snapshot (`internal/gateway/snapshot.go`)

- **The template is the source, the user file a copy (owner, 2026-12-13):** `internal/assets/settings/template.json`
  holds every frozen setting and install writes them into `<config dir>/settings.json` beside `statusLine`, `hooks`
  and the user keys, so sessions the launcher does not start get them too. A launcher session still takes the
  template's value from its snapshot, which sits above the user file. `claude-code doctor config` reports a frozen
  setting the file lacks or holds with another value; `claude-code configure fmt` changes whitespace only.
- **Every Claude launch** (the `bin/claude` shim, VS Code's `claudeProcessWrapper`) writes the template, after
  `launchConditions` and a caller's own `--settings`, to `state/settings/<sha12>.json` and passes it as `--settings`,
  which Claude Code layers above the user file. `CLAUDE_CODE_SETTINGS` names it for the session's hooks and commands.
- **Machine fragment (owner, 2026-12-10):** `state/settings/auto-mode.json` holds settings that name this machine's
  network and must never reach the public repo (`autoMode.environment`); every snapshot merges it over the template
  (`--settings` is a source `autoMode` is read from; project files are not).
  Rules every machine shares sit in the template's `autoMode.allow`, which keeps `"$defaults"` so Claude Code's own
  rules stay; a machine with nothing private to add has no fragment.
- **User keys (owner, 2026-12-10):** the keys in `settings/user.json` (UI, notification and plan-mode preferences)
  always show in the user file: every launch adds a missing one with its default and never overwrites a set value
  (`syncUserSettings`), and `install` seeds them.
- **Model:** every launch removes the `model` key `/model` saves; new sessions take the launcher's default, and a
  resume (`-r <id>`, `--continue`) without `--model` gets the model its transcript last ran on (`internal/gateway/resume.go`).
- **Session route (strict, owner 2026-12-10):** every Claude launch gets a `--session-id` and stores its complete
  `route.Resolved` in `state/launch/<id>.json` (`Resolved.Complete`: provider, profile, login, model, served id, CLI
  model, wire, runner, surface, exposure, endpoint, auth row). A launch whose route misses a field is refused. A
  resume returns to that provider and profile, pinned to the profile, unless the caller names another; it is refused
  when the stored route is incomplete or the new route's login or endpoint differs. A session with no record whose
  model names another provider asks before resuming there (terminal only; otherwise a note). An own-login launch (no
  selector, no provider-prefixed model) runs direct on the CLI's own sign-in unless `--proxy` is passed (`--direct` is the
  same as the default); a resume follows its stored route's direct flag unless `--proxy` or `--direct` is passed.
- **Claude's own aliases:** `default`, `best` and `opusplan` are `cli_aliases` rows in `internal/assets/models/defaults.json`
  (every field required). The launcher plans the row's model, and each `also` model, on the session's provider and
  profile; `opusplan` is handed to Claude as written, and a `[1m]` marker is put back on the served id.
- **Readers:** hooks use `assets.EffectiveSettings` (the session's snapshot); launches, `install` and agent sync use
  `assets.LayeredSettings` (current template over the user file). A frozen setting changes by editing the template
  and running `make install`; open sessions keep their snapshot.

## Format, backup, restore (`claude-code configure`)

```bash
claude-code configure fmt [--path F]          # whitespace only; order, duplicate keys, numbers kept
claude-code configure backup [--path F]       # snapshot into the vault's ring (twenty kept)
claude-code configure restore [<id>] [--path F]   # no id lists snapshots; restoring backs up the current file first
claude-code configure show                    # stored vault overlays and their sizes
```

Writes replace the resolved target by rename, so a symlinked `settings.json` stays a link and no reader sees a
half-written file. Invalid JSON is reported, not repaired. Secrets never go into `settings.json`
(`rules/credentials-proxy.md`).

## Vault overlays

Overlays change harness defaults without editing embedded assets. Kinds: `providers`, `capabilities`, `routing`,
`models`, `prices` (the names the loaders read; `docs/reference/providers.md`).

- `configure.Editor.StoreOverlay` takes YAML and decodes it strictly: an unknown key, a wrong type or trailing
  documents fail with a line and path, and the error never echoes the value. It validates before its one write; an
  identical edit writes nothing. `RenderOverlay` shows only the stored override, never merged defaults.
- Read or replace raw JSON with `claude-code vault overlay <--get|--set|--rm> <NAME> [JSON]`.

## VS Code (`claude-code configure vscode`, `internal/tools/vendorcfg/vscode`)

- `configure vscode [--picker-key K]` lists the `stable`, `insiders`, `remote` and `remote-insiders` settings files
  and plans the model picker; `--apply` writes it. The picker comes from the closed inventory and holds no credentials.
- The plan lists edits as `add`, `change`, `keep` or `remove`; only keys the caller names are owned, comments survive.
- Apply stops with "settings changed since planning" if the file moved on; otherwise it writes and keeps a backup of
  the old bytes and mode, or of absence, which `vscode.Revert` restores.

## Claude Desktop (`claude-code configure desktop`, `internal/tools/vendorcfg/desktop`)

- `configure desktop` lists the config path and MCP server names only; environment values are never shown.
- `desktop.Plan(path, desired, managed)` edits only MCP entries named in `managed`; foreign entries survive.
  `Apply` backs up before replacing; `Revert` restores bytes and permissions, or absence.
