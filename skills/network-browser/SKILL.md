---
name: network-browser
description: >-
  Set up browsers, open URLs on Mac/WSL/SSH/Tailscale, and drive Chrome or the built-in browser. Use for "open this
  link", "show me the page", "use chrome", "click through this site", "screenshot this page".
schema: 1
metadata:
  scope: global
  paths:
    - "internal/tools/browser/**"
    - "skills/network-browser/**"
  version: "2.0.0"
---

# Network browser

Three jobs, in order: know the machine's browsers, open links where the person sits, then drive a browser when a task
needs clicks. The detection and open code is package `internal/tools/browser`; it inspects the machine it runs on
only, so run it on the machine that has the browser.

## 1. Know the browsers

`browser.Detect` returns one `Info` per installed browser (`Name`, `Path`, `Default`, `CDPPort`, `CDPAvailable`,
`Platform`). `Default` marks the first one found in candidate order; it is not the system default setting.

| Platform | Looks for |
| --- | --- |
| `darwin` | Chrome, Chromium, Safari, Firefox in `/Applications`, then `PATH` |
| `linux` | `google-chrome`, `chromium`, `firefox` on `PATH`, `/usr/bin`, `/snap/bin` |
| `wsl` | Windows Chrome and Firefox under `/mnt/c/Program Files`, then the Linux binaries |

WSL is Linux whose `/proc/version` mentions `microsoft` or `wsl`. Chrome and Chromium report a CDP (Chrome DevTools
Protocol) status: `ProbeCDP` reads `http://127.0.0.1:<port>/json/version`, with the port from `CDP_PORT`, else
`CHROME_REMOTE_DEBUGGING_PORT`, else 9222. CDP is the control path for a Windows browser driven from WSL.

Chromium-family browsers (Chrome, Edge, Brave, Arc, Vivaldi, Chromium) can run the Claude browser extension; Safari
and Firefox have no such extension and can only be opened, not driven.

## 2. Open a link where the person sits

`browser.OpenURL(ctx, url, browserPath)` accepts only `http` and `https` URLs without whitespace or a leading `-`, and
a browser path that does not start with `-`.

| Platform | No browser path | With a browser path |
| --- | --- | --- |
| `darwin` | `open <url>` | `open -a <browser> <url>` |
| `wsl` | `cmd.exe /c start "" <url>` (cmd metacharacters escaped) | `<browser> <url>` |
| `linux` | `xdg-open <url>` | `<browser> <url>` |

The Databricks sign-in (`internal/ops/databricks/login.go`) opens its authorization URL through this package. Use
this package, not a bare `open` or `xdg-open`, so the URL is validated and the platform is chosen the same way.

### Over ssh, Tailscale SSH or Remote-SSH

`OpenURL` opens on the machine it runs on. Over ssh that is the remote box, which usually has no screen, so
`xdg-open` fails and no page appears. Then:

1. Print the URL for the person to open on their own screen. A sign-in URL with a localhost callback must be opened on
   the machine where the callback port listens, or the port forwarded with
   `ssh -L <port>:127.0.0.1:<port> <machine>`.
2. Or open it on the person's machine by running the opener there: `ssh <machine> open '<url>'` for a Mac, quoting
   the URL for the far shell. Machine names come from `tailscale status` (see the `tailscale` skill).
3. A person who works from a Mac into a WSL or Linux box sees pages on the Mac only when the opener runs on the Mac.

## 3. Drive a browser

When a task needs clicks, forms or screenshots, use the browser tools the host session offers; this repository ships
none of its own.

| Browser | Tools (when the host exposes them) |
| --- | --- |
| The person's Chrome | Claude in Chrome (`mcp__claude-in-chrome__*`) |
| The desktop app's built-in browser pane | The Claude Browser tools (`mcp__Claude_Browser__*`) |

- Load every browser tool you need in one tool-search call, look at the open tabs first, and work in a new tab.
- If the tools do not answer, find out which machine the extension runs on and check its browser there (section 1);
  on WSL check the CDP port.
- If no browser tool is available, say so and give the URL for the person to open.

## Gotchas

- Run detection on the machine where the browser is; it reports that machine only.
- The Chrome tools act in the Chrome where the extension runs, usually the person's own computer. A remote box is not
  that browser.
- Never trigger an alert, confirm or prompt dialog; it blocks the extension until the person dismisses it.
- After two or three failed attempts at the same action, stop and ask the person; more retries will not help.
- Close every tab you opened.
