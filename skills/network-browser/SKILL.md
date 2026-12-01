---
name: network-browser
description: >-
  Set up browsers (`claude-code network browser`), open URLs on Mac/WSL/SSH/Tailscale, and drive Chrome or the
  built-in browser. Use for "open this link", "show me the page", "use chrome", "click through this site",
  "screenshot this page".
allowed-tools: mcp__claude-in-chrome, mcp__Claude_Browser, mcp__remote-devices__Claude_Browser
metadata:
  scope: harness
  paths: "internal/remote/network/**"
---

# Network browser

Three jobs, in order: know the machine's browsers, open links where the person sits, then drive a browser when
a task needs clicks. Loading this skill pre-approves the browser tools for the turn it loads in (`allowed-tools`);
the auto-mode classifier may still review some Chrome actions.

## 1. Know the browsers

`claude-code network browser` lists the browsers, the system default (Linux: from `xdg-settings`/`xdg-mime`) and
each one's control paths; an installed browser that is not ready gets an indented `fix:` line with the exact next
step (`fix` field with `--format json`).

| Column | Meaning |
| --- | --- |
| `host` | the native-messaging host the Claude in Chrome extension talks through: `ready`, `no-host`, `unsupported` |
| `extension` | the Claude extension: `ready`, `disabled`, `no-extension`, `no-host`, `not-installed`, `unsupported` |
| `cdp` | Chrome DevTools Protocol, the WSL control path: `available`, `ready`, `not-installed`, `unsupported` |

Chromium-family browsers (chrome, edge, brave, arc, vivaldi, chromium) can run the Claude extension; Safari and
Firefox have no Claude extension. `--setup --browser <b>` acts where it can: on WSL it starts the Windows browser with
CDP and registers the chrome-devtools MCP; elsewhere it opens the extension install page in the named browser (Linux:
`gtk-launch`, the browser's binary, else `xdg-open`) or prints the fix. `--dry-run` shows the actions first.

## 2. Open a link where the person sits

Use `claude-code network browser --open <url>` (or a file path); it knows where the screen is. Install writes
`~/.claude/bin/browser`, which runs the same verb; it does not set `$BROWSER`.
To route other tools' links (CLIs that honour `$BROWSER`) the same way, the person adds
`export BROWSER=~/.claude/bin/browser` to their shell rc on that machine; `echo $BROWSER` shows whether it is set.
The route the verb picks, first match wins:

| Situation | Where the link opens |
| --- | --- |
| `BROWSER=none` | printed, for the person to click |
| `$BROWSER` names another program | that program |
| A sign-in link (device code, OAuth) | this machine's desktop (WSL: the Windows desktop of that box), never VS Code |
| A live VS Code window is attached (Remote-SSH included) | the person's own machine, through that window |
| Local session, no SSH | this desktop: `open` (macOS), `wslview` or PowerShell `Start-Process` (WSL), `xdg-open` (Linux) |
| SSH with no VS Code window | printed |

When the person works from a Mac into WSL or a Linux box over VS Code Remote-SSH or Tailscale SSH, the VS Code row is
what puts the page on their Mac screen. If it printed instead, no VS Code window is attached: give them the URL, or
open it on their machine with `claude-code --host <mac-host> network browser --open <url>` (runs the verb on that
tailnet host over ssh; `--host auto` uses `CLAUDE_REMOTE_HOST`). Sign-in links are the exception: they stay on the
machine that asked, so a login run on a remote box opens on that box's desktop or prints. To sign in from your own
screen, start it from your own machine: `claude-code --host <box> databricks login` runs it on the box and forwards
the callback port back; `--host-browser` opens the box's browser instead. In contrast,
`claude-code --remote <box> databricks login` opens on `<box>` and seals the token locally.
See `rules/harness/network.md` and `rules/harness/credentials-proxy.md` → Databricks service-principal identity.

## 3. Drive a browser

| Browser | Tools | Read first |
| --- | --- | --- |
| The person's Chrome | `mcp__claude-in-chrome__*` | synced `chrome-browser` skill |
| Claude desktop browser pane | `mcp__Claude_Browser__*` or remote equivalent | synced `built-in-browser` skill |

Synced skills live at `skills/synced/<bucket>/<name>/SKILL.md` in the account's config, not necessarily in a lane.
If absent, report that rather than assume `skills/<name>/` exists.
The remote pane uses `mcp__remote-devices__Claude_Browser__*`.

If the tools do not answer, run `claude-code network browser` on the extension's machine and fix the row whose
`extension` or `host` is not `ready` with `--setup`. Load every browser tool you need in one ToolSearch call, look at
the open tabs first, and work in a new tab.

## Gotchas

- Run `claude-code network browser` on the machine where the browser is, because it inspects that machine only.
- `--setup` never writes the native host; `claude --chrome` does.
- Use `network browser --open`, not `open` or `xdg-open`, because only the verb knows where the person's screen is.
- The Chrome tools act in the Chrome where the extension runs, usually the person's Mac; the remote box is not it.
- Never trigger an alert, confirm or prompt dialog; it blocks the extension until the person dismisses it.
- After two or three failed attempts at the same action, stop and ask the person; more retries will not help.
- Remote `--host` and browser setup are stated once; see `rules/harness/network.md` → Network, Web, MCP, Cleanup.
