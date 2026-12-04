---
name: tailscale
description: >-
  Reach other machines on the tailnet through `internal/ops/remote`: run a command on a machine, or leave the network
  through one, over plain ssh; inspect the tailnet with the vendor `tailscale` CLI. Use when a task names another
  machine, asks which machines are online, or needs a request to exit from a different address.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/ops/remote/**"
    - "skills/tailscale/**"
  version: "1.0.0"
---

# Tailscale remote access

Tailscale is the engine for remote access: it names the machines and carries the traffic. The harness adds two
capabilities on top, both in package `internal/ops/remote`. Everything else about a tailnet is the owner's, run with the
vendor `tailscale` CLI.

## Two capabilities

| Capability | API | What it does |
| --- | --- | --- |
| Run on a machine | `Client.Run`, `Client.Harness`, `Client.Attach` | Runs an argv on a machine, streams stdio back |
| Leave through a machine | `Client.Egress` | Opens a SOCKS5 tunnel through a machine for one process |

- `Run` quotes each word for the far shell and ends with `Result{ExitCode, SSHFailed}`. A non-zero remote exit is a
  result, not an error; `SSHFailed` (ssh status 255) means the command may never have run.
- `Run` uses `BatchMode=yes` and a connect timeout (default 5s), so a password or unknown host key fails with ssh's
  reason and never prompts. It also ends the far command within a second of the ssh session closing.
- `Harness` runs the far side's `claude-code` with args: a remote verb is the same verb over there.
- `Attach` returns the `ssh -t ... tmux attach-session -t <session>` argv; the caller execs it.
- `Egress` runs `ssh -N -D 127.0.0.1:<free port>` to the machine for that one process and returns a `Tunnel` whose
  `Runtime` is a `servers.ServerRuntime` of kind `egress`. `Tunnel.Close` ends the ssh process group. When the machine
  is already this node's active exit node, no tunnel opens and the path is `tailnet_exit`.
- `Probe` runs `true` on a machine and reports whether ssh answered, with ssh's last stderr line as the reason.

## How machines are found

`Client.Machines` runs `tailscale status --json` (binary: `Options.Tailscale`, else `tailscale` on PATH, else the macOS
app's bundled CLI) and returns this node first, then peers sorted by name. Each `Machine` has the MagicDNS name
(`DNSName`, the ssh destination), first label (`Name`), `OS`, `Online`, `Self`, `ExitNode` and `TailscaleSSH`.
There is no host registry and no ssh-config discovery: a machine exists if the tailnet lists it.

Transport is plain `ssh <MagicDNS name>`: Tailscale SSH where the target has it on, the ordinary `sshd` over the
tailnet otherwise. The harness keeps no keys or connection sharing of its own.

## What the harness never does

- Change tailnet routing: no exit-node, subnet-route or app-connector changes. `Egress` reports an active exit node
  and never sets one. A route change once looped traffic through a home gateway and took a provider down.
- Embed a tailnet node (`tsnet`): every process would become its own node.

## Left out (not built yet)

The binary has no `remote` verb, no `--host <machine>` and no `--remote <machine>` flag. When added, they call
`Run`/`Harness` (`--host`) and `Egress` (`--remote`); `doctor` will call `Probe` per machine. Until then the package
is reachable from Go only. Do not cite those flags to a user.

## Inspect a tailnet with the vendor CLI

Read-only commands first. Add `--json` where offered. On macOS without `tailscale` on PATH, use
`/Applications/Tailscale.app/Contents/MacOS/Tailscale`.

| Need | Command |
| --- | --- |
| Machines and online state | `tailscale status` (`--json` for scripts) |
| This node's addresses | `tailscale ip -4` (`tailscale ip <machine>` for a peer) |
| Is a peer reachable, and how | `tailscale ping <machine>` (reports `direct` or `via DERP`) |
| Run a TCP connection by name | `tailscale nc <machine> <port>` |
| Open a shell | `tailscale ssh <machine>`; plain `ssh <machine>` also works over MagicDNS |
| Current preferences | `tailscale get` and `tailscale exit-node` (lists exit nodes) |
| Network conditions | `tailscale netcheck` |
| Serve a local port on the tailnet | `tailscale serve --bg <port>`; `tailscale serve status`; `tailscale serve reset` |
| Serve it on the public internet | `tailscale funnel --bg <port>`; `tailscale funnel status` |

Gotchas:

- `status` shows a peer as `offline` or `idle`; `idle` still answers. Ping before concluding it is down.
- `tailscale ssh` works only where the target runs Tailscale SSH (`Machine.TailscaleSSH`); the macOS app may not.
- `funnel` publishes to the public internet; `serve` stays on the tailnet. Check `status` after either.
- Changing `up`, `set`, `down` or `exit-node` settings changes routing for the whole machine: the owner runs those.
