---
scope: harness
paths:
  - "internal/ops/install/**"
  - "internal/ops/configure/**"
  - "internal/ops/vscode/**"
  - "internal/ops/desktop/**"
  - "internal/cli/install.go"
  - "internal/cli/configure.go"
  - "Makefile"
---

# Settings Management

`settings.json` belongs to the owner. The harness creates it once, may reformat or back it up when asked, and on
its own changes only the hook binary's own entries (owner ruling, 2026-12-07). Editor and desktop configs are changed
only as a plan the caller applies and can revert. Overlays for harness defaults live in the vault, not in
`settings.json`.

## Seeding (`claude-code install`, `internal/ops/install`)

```bash
claude-code install [--dry-run] [--bin-dir D] [--replace] [--root R] [--config-dir C] [--codesign ID]
  [--link PATH=TARGET]... [--links-only] [--format text|json]
```

- Builds `claude-code`, `.hookd` and `.rtkwrap` into `--bin-dir`, then the settings step, then links. `--dry-run`
  prints the plan and changes nothing.
- **A new `settings.json` is seeded with one hook entry per event** that the installed `.hookd --events` prints
  (each runs `.hookd <Event>`), plus the status line (`claude-code statusline`). Paths under home are written as
  `$HOME/...` (`SeedDocument`). Without the hook binary the seed holds the status line only, and the step says why.
- **In an existing file install manages only the `.hookd` entries** (`reconcileHooks`): an event `.hookd --events`
  lists and the file lacks gets a seed-form entry, and a `.hookd` entry for an event no module declares is removed
  with any group or event key it leaves empty. Every other byte stays, foreign commands in the same group included.
  The old file is copied to `state/backups/settings/` first and the step reads `replaced  hook entries added: ...`.
- **Already configured is a skip:** with nothing to add or remove the step is `kept` and no backup is written.
  `--dry-run` shows `keep ... will fix: ...`. A file whose layout the writer cannot reproduce byte for byte (one
  line, CRLF) is left alone and the findings are listed; `claude-code configure fmt` gives it a layout that works.
  Entries under a wrong key, matchers and timeouts are reported by `doctor hooks`, never edited.
- After settings, two index steps run: `memory` (`memory.db` and `MEMORY.md`; a missing `memory/` is created empty)
  and `guidance` (`guidance.db`). Each reports `unchanged` when current; a failure is reported and the links still run.
- **Other agents' hook files** (codex, copilot, gemini, opencode) are synced after the indexes when the agent's
  config directory exists; `claude-code agents sync --agent <name>` runs one alone (`docs/reference/hooks.md`).
- `make install` compiles, then runs `claude-code install` with `INSTALL_DIR` and `CONFIG_DIR` (both default to
  the checkout), so it seeds `settings.json` there when none exists and keeps an existing one's hook entries current.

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

## VS Code (`claude-code configure vscode`, `internal/ops/vscode`)

- `configure vscode [--picker-key K]` lists the `stable`, `insiders`, `remote` and `remote-insiders` settings files
  and plans the model picker; `--apply` writes it. The picker comes from the closed inventory and holds no credentials.
- The plan lists edits as `add`, `change`, `keep` or `remove`; only keys the caller names are owned, comments survive.
- Apply stops with "settings changed since planning" if the file moved on; otherwise it writes and keeps a backup of
  the old bytes and mode, or of absence, which `vscode.Revert` restores.

## Claude Desktop (`claude-code configure desktop`, `internal/ops/desktop`)

- `configure desktop` lists the config path and MCP server names only; environment values are never shown.
- `desktop.Plan(path, desired, managed)` edits only MCP entries named in `managed`; foreign entries survive.
  `Apply` backs up before replacing; `Revert` restores bytes and permissions, or absence.
