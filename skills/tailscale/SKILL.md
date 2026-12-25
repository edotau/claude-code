---
name: tailscale
description: >-
  Configure and use Tailscale mesh VPN (SSH, Serve, Funnel, ACLs, MagicDNS, Aperture, tsnet). Use for Tailscale
  networking, remote machines, exposing services, Aperture, or tsnet.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/tools/remote/**"
    - "skills/tailscale/**"
  version: "2.0.0"
---

# Tailscale

Tailscale builds a private WireGuard mesh between your devices. This skill covers using it (install, CLI, routing,
access control, sharing, the API, Aperture, tsnet) and how this harness uses it for remote access. The references
hold stable concepts and the commands checked against `tailscale -h` (1.104.7); for details that change (Aperture,
API fields, error pages) fetch the docs URL the reference names, through `skills/web-explorer/SKILL.md`.

## How the harness uses Tailscale

Package `internal/tools/remote` makes Tailscale the engine for remote access. It has two capabilities.

| Capability | Command | What it does |
| --- | --- | --- |
| Run on a machine | `claude-code remote run <host> -- <cmd...>` | Runs an argv there, streams stdio back |
| Run the far harness | `claude-code remote harness <host> -- <args>` | The same verb on the far side |
| Attach to a session | `claude-code remote attach <host> <session>` | Attaches to a remote tmux session |
| Use this Mac's sign-ins over ssh | `claude-code remote desktop [-- <cmd...>]` | A shell or command with the desktop's unlocked keychain |
| Join without a browser | `claude-code tailscale --connect` | Signed out, joins with a one-time key |
| Leave through a machine | `claude-code remote egress <host>` | SOCKS5 tunnel out for one process |

`claude-code remote machines` lists this node and its peers; `claude-code remote probe [<host>...]` checks ssh on
them. Each command calls the function of the same name in the package (`Client.Run`, `Client.Harness`,
`Client.Attach`, `Client.Egress`, `Client.Machines`, `Client.Probe`).

- `Run` quotes each word for the far shell and ends with `Result{ExitCode, SSHFailed}`. A non-zero remote exit is a
  result, not an error; `SSHFailed` (ssh status 255) means the command may never have run.
- When Tailscale SSH's policy asks for approval ("requires an additional check"), ssh would wait on the printed link
  forever. Every ssh the package starts watches for that prompt (`checkWatch`): `Run`, `Harness` and `Egress` stop at
  once with a `CheckError` that names the machine and the link, and the sign-in opener (`OpenURLForward`) prints the
  link and goes on by itself once the person approves it.
- `Run` uses `BatchMode=yes` and a connect timeout (default 5s), so a password or unknown host key fails with ssh's
  reason and never prompts. It also ends the far command within a second of the ssh session closing.
- `Harness` runs the far side's `claude-code` with args: a remote verb is the same verb over there.
- `Attach` returns the `ssh -t ... tmux attach-session -t <session>` argv; the caller execs it.
- `Egress` runs `ssh -N -D 127.0.0.1:<free port>` to the machine for that one process and returns a `Tunnel` whose
  `Runtime` is a `servers.ServerRuntime` of kind `egress`. `Tunnel.Close` ends the ssh process group. When the machine
  is already this node's active exit node, no tunnel opens and the path is `tailnet_exit`.
- `Probe` runs `true` on a machine and reports whether ssh answered, with ssh's last stderr line as the reason.

### Working on a Mac over ssh

macOS keeps the login keychain locked in an ssh login, so Codex and Copilot on their own login, `gh` and `git push`
cannot sign in there. The LaunchAgent `com.claude-code.desktop` keeps a tmux server in the desktop login session
(socket `state/desktop/tmux.sock`, directory mode 0700), where the keychain is open.

- A full-screen harness launch from an ssh terminal runs in that session by itself. A dropped connection leaves it
  running: `remote desktop --attach <session>`. One-shot prompts, subcommands and piped launches relay only for `codex`
  and `copilot`, and print as they do locally.
- Commands that start agents (`agents dispatch`, `agents review`, `plan run`, `review run`, `workflow run`) run there
  too and end with the ssh connection, as before.
- `remote desktop -- <cmd...>` does the same for any command and keeps its stdin, stdout, stderr and exit code apart.
- Anyone who can ssh in as this user can use its keychain sign-ins. After a reboot, log in to the desktop once.
- With no tmux or no desktop login, a launch says so and runs in the ssh login as before.

### Joining the tailnet

`tailscale --connect` on a signed-out machine creates a single-use, pre-approved auth key that lasts five minutes with
the vault's `TAILSCALE_API_KEY` and gives it to `tailscale up` on stdin. With no token, or one that expired, it signs in
with the browser. API tokens expire after at most 90 days; renew the vault entry before then.

### How machines are found

`Client.Machines` runs `tailscale status --json` (binary: `Options.Tailscale`, else `tailscale` on PATH, else the macOS
app's bundled CLI) and returns this node first, then peers sorted by name. Each `Machine` has the MagicDNS name
(`DNSName`, the ssh destination), first label (`Name`), `OS`, `Online`, `Self`, `ExitNode` and `TailscaleSSH`.
There is no host registry and no ssh-config discovery: a machine exists if the tailnet lists it.

Transport is plain `ssh <MagicDNS name>`: Tailscale SSH where the target has it on, the ordinary `sshd` over the
tailnet otherwise. The harness keeps no keys or connection sharing of its own.

### What the harness never does

- Change tailnet routing: no exit-node, subnet-route or app-connector changes. `Egress` reports an active exit node
  and never sets one. A route change once looped traffic through a home gateway and took a provider down.
- Embed a tailnet node (`tsnet`): every process would become its own node. [tsnet.md](references/tsnet.md) is for
  Go programs you write yourself.

## Find your task

- Install on a platform (macOS variants, static binaries, WSL): [installation.md](references/installation.md)
- Reach my home machine from anywhere (MagicDNS, SSH, auth keys, key expiry):
  [common-tasks.md](references/common-tasks.md)
- Reach LAN gear that cannot run Tailscale, or link two sites: [subnet-routers.md](references/subnet-routers.md)
- Route all my traffic through home (untrusted Wi-Fi, travel, geo): [exit-nodes.md](references/exit-nodes.md)
- Remote desktop, slow or relayed links, DERP, NAT, DNS problems, Tailnet Lock:
  [connectivity.md](references/connectivity.md)
- Look up an error or status message: [error-messages.md](references/error-messages.md)
- Control who can reach which device, or fence off an agent: [access-control.md](references/access-control.md)
- Send a file or sync a folder (Taildrop, Taildrive); expose a service privately (Serve) or publicly (Funnel):
  [sharing-and-publishing.md](references/sharing-and-publishing.md)
- Reach a home model server (Ollama, LM Studio) from my devices: [installation.md](references/installation.md), then
  Serve in [sharing-and-publishing.md](references/sharing-and-publishing.md)
- Centralize LLM API keys, see cost and usage, set quotas, govern MCP tools: [aperture.md](references/aperture.md)
- Build a Go program that joins the tailnet, or give an agent its own identity: [tsnet.md](references/tsnet.md)
- Script the tailnet (devices, DNS, policy file, webhooks, auth keys): [api.md](references/api.md)
- Look up a CLI command or flag: [cli.md](references/cli.md)

## Gotchas

- Fetch current documentation through `skills/web-explorer/SKILL.md`; if no fetch route works, give the URL and mark
  the detail unverified.
- `cli.md` is a summary: run `tailscale <subcommand> --help` before suggesting a flag. Flags differ by platform.
- Write new policy rules as grants, not ACLs: grants cover network access plus application capabilities (Aperture,
  Taildrive). Read ACLs only to understand or convert an existing policy.
- Grants cover access rules only; `"ssh"`, `"autoApprovers"`, `"nodeAttrs"` (for example Funnel), `"postures"`,
  `"groups"` and `"tagOwners"` keep their own syntax.
- Convert ACLs as in [access-control.md](references/access-control.md); comparison page:
  <https://tailscale.com/docs/reference/grants-vs-acls>.
- User devices belong to a user account; servers and other non-user devices should be tagged and joined with auth keys.
- Commands that change tailnet settings (`up`, `set`, `serve`, `funnel`, `logout`, `lock`) are the owner's to run; an
  agent inspects with `status`, `ip`, `ping`, `netcheck`, `whois` and `dns` and proposes the change.

## Provenance

The reference topics follow the structure of the public `tailscale/tailscale-skill` project (BSD-3-Clause); the text
here is rewritten.
