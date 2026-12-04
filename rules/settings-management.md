---
scope: harness
paths:
  - "internal/ops/install/**"
  - "internal/ops/configure/**"
  - "internal/ops/vscode/**"
  - "internal/ops/desktop/**"
  - "Makefile"
---

# Settings Management

`settings.json` belongs to the owner. The harness creates it once, may reformat or back it up when asked, and never
rewrites its content on its own. Editor and desktop configs are changed only as a plan the caller applies and can
revert. Overlays for harness defaults live in the vault, not in `settings.json`.

## `settings.json`

- **Seed only when absent (`internal/ops/install`):** `Plan` reports the settings step as `keep` when the file exists;
  `Apply` opens it with `O_EXCL`, so an existing file is never overwritten, even in a race. The seed is `{}` unless
  the caller passes content.
- **`make install` copies binaries only:** it installs `claude-code`, `.hookd` and `.rtkwrap` from `bin/` into
  `INSTALL_DIR` (default `~/.local/bin`) and does not touch `settings.json`.
- **Format (`configure.Format`):** whitespace only (`json.Indent`); member order, duplicate keys and number spelling
  stay as written. Invalid JSON is reported, not repaired.
- **Backup and restore (`configure.Editor`):** snapshots go to the vault's settings backup ring (twenty kept;
  `claude-code vault ls backups`). `Restore` backs up the current file first, then writes the chosen snapshot.
- **Writes are atomic:** the resolved target is replaced by rename, so a symlinked `settings.json` stays a link and
  no reader sees a half-written file.
- Secrets never go into `settings.json` (`rules/credentials-proxy.md`).

## Vault overlays (`internal/ops/configure`)

Overlays change harness defaults without editing embedded assets. Kinds: `providers`, `capabilities`, `routing`,
`models`, `prices` (the same names the loaders read; see `rules/providers.md`).

- **Edit as YAML, store as JSON.** `StoreOverlay` decodes strictly: an unknown key, a wrong type or trailing
  documents fail with a line and path, and the error never echoes the value.
- **Validate before the one write:** a failed edit leaves the stored overlay unchanged; an identical edit writes
  nothing. `RenderOverlay` shows only the stored override, never merged defaults.
- Read or replace raw JSON directly with `claude-code vault overlay <get|set|rm> <NAME> [JSON]`.

## VS Code (`internal/ops/vscode`)

1. `Locate` finds `settings.json` for the `stable`, `insiders`, `remote` and `remote-insiders` editions.
2. `Plan(path, Desired)` lists edits as `add`, `change`, `keep` or `remove`; only keys named in `Desired` are owned,
   and comments in removed members are kept.
3. `Apply` returns "settings changed since planning" when the file moved on (re-run `Plan`); otherwise it
   writes and returns a `Backup` that records the old bytes and mode, or that the file was absent.
   `Revert(backup)` restores exactly that state.

The model picker is built from the closed inventory (`BuildPicker`); it lists identity and limits, never credentials.

## Claude Desktop (`internal/ops/desktop`)

1. `Locate` finds the Claude Desktop config under the OS config directory.
2. `Plan(path, desired, managed)` edits only MCP entries whose names are in `managed`; foreign entries survive.
3. `Apply` backs up before replacing; `Revert(backup)` restores bytes and permissions, or absence.
4. `Read` returns a names-only view; environment values are left out of anything rendered.
