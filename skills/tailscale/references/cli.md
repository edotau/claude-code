# Tailscale CLI

For an agent operating `tailscale` on the user's machine (Linux, macOS, Windows; iOS and Android have no CLI). The
flags below were checked against `tailscale <subcommand> --help` on 1.104.7 (macOS). Platforms differ, so:

1. Run `tailscale <subcommand> --help` for any flag not listed or any "unknown flag" failure.
2. Otherwise read <https://tailscale.com/docs/reference/tailscale-cli>.

## Operating rules

- **Decisions**: parse `tailscale status --json` (stable keys; the table layout is not).
- **Resolve names**: `tailscale ip <hostname>` instead of hard-coded addresses, which can change on re-auth.
- **Destructive commands** (the owner's to run): `logout` unregisters the device, while `down` only disconnects;
  `lock disable` needs a recovery secret and weakens security; `up --reset` resets every flag you did not repeat.
- **Privilege**: on Linux most `set` and `up` calls need root, or `sudo tailscale set --operator=$USER` once. On
  macOS and Windows the GUI client owns the daemon, and CLI changes may need elevation.
- **Not installed**: say so; do not invent output. See [installation.md](installation.md).

## Where the CLI lives

- **macOS standalone**: Settings > CLI integration installs `/usr/local/bin/tailscale`.
- **macOS App Store**: `/Applications/Tailscale.app/Contents/MacOS/Tailscale <command>`; scripts set
  `TAILSCALE_BE_CLI=1` to force CLI mode.
- **Linux and Windows**: on `PATH`.

## Connect and authenticate

```bash
tailscale up --auth-key=tskey-auth-xxxxx   # headless: servers, CI; "file:<path>" reads the key from a file
tailscale up --login-server=https://...    # a custom control server
tailscale up --qr                          # QR code for the login URL
tailscale switch --list                    # accounts on this device
tailscale switch <id>                      # change account
```

Useful `up` flags: `--accept-routes`, `--accept-dns`, `--hostname`, `--shields-up` (refuse inbound), `--force-reauth`,
`--reset`, `--advertise-tags` (tags must be owned in the policy file), `--timeout` (how long to wait for Running;
default forever), `--json`.

## Status and diagnostics

```bash
tailscale status --peers=false   # only this device; --active shows peers with live sessions; --json
tailscale ip -4                  # this device's IPv4 (-6 for IPv6); `tailscale ip <host>` for a peer
tailscale whois 100.64.1.2       # owner, hostname and tags behind a tailnet address (--json)
tailscale version --daemon       # daemon version, which may differ from the client
tailscale netcheck               # NAT type, UPnP/NAT-PMP/PCP, preferred DERP region, DERP latencies
tailscale ping <host>            # tailnet-level ping; reports direct or via DERP
tailscale ping --icmp <host>     # ICMP through the tunnel (also --tsmp, --peerapi, --c <count>)
tailscale nc <host> <port>       # netcat-like TCP test over the tailnet
tailscale dns status             # DNS configuration (--all, --json)
tailscale dns query <name>       # resolve a name through Tailscale DNS
```

Flow for a connection problem: `status` (online, peer visible?) then `ping` (direct or DERP?) then `netcheck` (NAT
type, UDP reachable?). A relayed ping usually means UDP is blocked or one side sits behind a strict NAT; see
[connectivity.md](connectivity.md).

## Preferences: `tailscale set` and `tailscale get`

`set` changes a preference without reconnecting and takes most `up` flags. `tailscale get <setting|all>` reads them.

```bash
tailscale set --ssh                           # run the Tailscale SSH server
tailscale set --advertise-exit-node           # offer this device as an exit node
tailscale set --exit-node=<ip-or-hostname>    # use an exit node (empty value stops)
tailscale set --exit-node-allow-lan-access    # keep LAN access while using one
tailscale set --advertise-routes=10.0.0.0/24  # advertise subnet routes
tailscale set --accept-routes                 # accept advertised routes (Linux)
tailscale set --operator=$USER                # let a non-root user manage Tailscale
tailscale set --auto-update
tailscale set --webclient                     # web interface on port 5252
tailscale set --advertise-connector           # app connector
tailscale set --relay-server-port=<port>      # run a peer relay
tailscale exit-node list                      # exit nodes the tailnet offers; `suggest` picks one
```

## Serve and Funnel

```bash
tailscale serve --bg 3000                              # HTTPS :443 on the tailnet -> local :3000 (--bg persists)
tailscale serve --bg --set-path=/docs /path/to/files   # serve a directory under /docs
tailscale serve --bg --set-path=/health text:OK        # static text
tailscale serve --bg --tcp=5432 tcp://localhost:5432   # raw TCP
tailscale serve --bg --tls-terminated-tcp=5432 tcp://localhost:5432
tailscale serve https+insecure://localhost:8443        # upstream with a self-signed certificate
tailscale serve status                                 # (--json)
tailscale serve --https=443 --set-path=/docs off       # remove one handler
tailscale serve reset                                  # remove everything

tailscale funnel --bg 3000                             # same, public on the internet
tailscale funnel status
tailscale funnel reset
```

Serve provisions a TLS certificate for the device's full name. `serve` also has `--service`, `advertise`, `drain`,
`clear`, `get-config` and `set-config` for Tailscale Services.
Funnel limits: [sharing-and-publishing.md](sharing-and-publishing.md).

## Files

```bash
tailscale file cp photo.jpg my-laptop:           # Taildrop send; the trailing colon is required
tailscale file get --wait /path/to/download/dir  # wait for a transfer, then move it out of the inbox

tailscale drive share docs /home/user/Documents  # Taildrive: share a folder
tailscale drive list
tailscale drive rename docs documents
tailscale drive unshare docs
```

A Taildrive share appears under `\\<machine>\tailscale\<share>` on Windows, or over WebDAV elsewhere.

## Security and administration

- `tailscale lock ...`: Tailnet Lock, see [connectivity.md](connectivity.md).
- `tailscale cert <machine>.<tailnet>.ts.net` writes `.crt` and `.key` files (`--cert-file`, `--key-file`); renewing
  them and reloading the service is the operator's job unless an integration manages it.
- `tailscale update --dry-run | --yes`; `tailscale version --upstream` shows the newest released version.
- `tailscale bugreport` prints an identifier to share with support.
- `tailscale configure kubeconfig <hostname>`, and on macOS `configure sysext` and `configure mac-vpn`.
- `tailscale metrics print` (Prometheus text) and `tailscale metrics write <path>`.
- `tailscale syspolicy list` and `reload` show MDM-managed settings.
- `tailscale completion bash|zsh|fish|powershell` prints a shell completion script.
- `tailscale web` runs a local web interface for managing the node.
