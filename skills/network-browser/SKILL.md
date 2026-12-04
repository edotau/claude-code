---
name: network-browser
description: >-
  Detect installed browsers and open a URL on macOS, Linux and WSL, including from an ssh session, through
  `internal/tools/browser`. Use for "open this link", "which browsers are installed", or when a login flow needs a
  browser.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/tools/browser/**"
    - "skills/network-browser/**"
  version: "1.0.0"
---

# Network browser

Know which browsers a machine has, then open a link where the person sits. The package inspects the machine it runs on
only; run it on the machine that has the browser.

## Detect

`browser.Detect` returns one `Info` per installed browser (`Name`, `Path`, `Default`, `CDPPort`, `CDPAvailable`,
`Platform`). The first one found is marked `Default`: it is the first in candidate order, not the system default.

| Platform | Looks for |
| --- | --- |
| `darwin` | Chrome, Chromium, Safari, Firefox in `/Applications`, then `PATH` |
| `linux` | `google-chrome`, `chromium`, `firefox` on `PATH`, `/usr/bin`, `/snap/bin` |
| `wsl` | Windows Chrome and Firefox under `/mnt/c/Program Files`, then the Linux binaries |

WSL is Linux whose `/proc/version` mentions `microsoft` or `wsl`. Chrome and Chromium report a CDP (Chrome DevTools
Protocol) status: `ProbeCDP` reads `http://127.0.0.1:<port>/json/version`. The port is `CDP_PORT`, else
`CHROME_REMOTE_DEBUGGING_PORT`, else 9222.

## Open

`browser.OpenURL(ctx, url, browserPath)` accepts only `http` and `https` URLs without whitespace or a leading `-`, and
a browser path that does not start with `-`. The command it runs:

| Platform | No browser path | With a browser path |
| --- | --- | --- |
| `darwin` | `open <url>` | `open -a <browser> <url>` |
| `wsl` | `cmd.exe /c start "" <url>` (cmd metacharacters escaped) | `<browser> <url>` |
| `linux` | `xdg-open <url>` | `<browser> <url>` |

The Databricks sign-in (`internal/ops/databricks/login.go`) opens its authorization URL through this package.

## Over ssh

`OpenURL` opens on the machine it runs on. Over ssh that is the remote box, which usually has no screen, so
`xdg-open` fails and no page appears. In that case:

1. Print the URL for the person to open on their own screen. A sign-in URL with a localhost callback must be opened on
   the machine where the callback port listens, or forwarded with `ssh -L <port>:127.0.0.1:<port> <machine>`.
2. Or open it on the person's machine by running the opener there: `ssh <machine> open '<url>'` for a Mac,
   quoting the URL for the far shell. Machine names come from `tailscale status` (see the `tailscale` skill).

## Left out (not built yet)

- The `claude-code network browser` verb (`--open`, `--setup`, listing): the binary has no `network` command, so the
  package is reachable from Go only. Do not cite the verb.
- Routing by session type (VS Code window, `$BROWSER`, ssh versus local) and Claude-in-Chrome extension checks.
- Driving a browser (clicks, screenshots): no browser-control tool exists in this lane.
