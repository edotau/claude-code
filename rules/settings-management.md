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

`settings.json` belongs to the owner. The harness creates it once, may reformat or back it up when asked, and never
rewrites its content on its own. Editor and desktop configs are changed only as a plan the caller applies and can
revert. Overlays for harness defaults live in the vault, not in `settings.json`.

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
- **An existing file is never rewritten:** the plan shows `keep  settings.json exists; owner-edited, never rewritten`,
  and the write opens with `O_EXCL`, so a file created in a race is kept too.
  The step also lists the hook events the file has no entry for (`; no hook entry for: SubagentStart`); report only.
- After settings, two index steps run: `memory` (`memory.db` and `MEMORY.md`; a missing `memory/` is created empty)
  and `guidance` (`guidance.db`). Each reports `unchanged` when current; a failure is reported and the links still run.
- `make install` compiles, then runs `claude-code install` with `INSTALL_DIR` and `CONFIG_DIR` (both default to
  the checkout), so it seeds `settings.json` there when none exists.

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
`models`, `prices` (the names the loaders read; `rules/providers.md`).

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
