# Connectivity: direct paths, peer relays, DERP and Tailnet Lock

The connection model is stable; peer relay flags, DERP regions and Tailnet Lock subcommands change. Fetch the page
named below before giving exact names, region ids or Tailnet Lock steps.

## Model

Three paths are tried in order and all stay WireGuard-encrypted end to end (relays cannot read traffic). The path is
chosen per pair of peers:

1. **Direct**: NAT traversal (STUN, port mapping). Preferred.
2. **Peer relay**: a relay device you run on the tailnet; lower latency than DERP.
3. **DERP relay**: Tailscale's global relay network. Always works.

| Peer A | Peer B | Result |
| --- | --- | --- |
| No NAT | Any | Direct |
| Easy NAT | Easy NAT | Direct |
| Easy NAT | Hard NAT | Relayed |
| Hard NAT | Hard NAT | Relayed |

"Easy NAT" means UPnP, NAT-PMP or PCP, full-cone, or a consistent port mapping (IPv6 counts as easy). "Hard NAT" means
symmetric NAT, CGNAT or a strict firewall. DERP also carries connection setup: even a direct connection first
exchanges DISCO packets through DERP.

## Peer relay

On the relay device (Linux, macOS or Windows; not iOS or Android), with the port reachable by clients:

```bash
tailscale set --relay-server-port=<port>
```

Tag the relay devices and grant the capability, which takes no parameters:

```json
"grants": [{
  "src": ["autogroup:member"],
  "dst": ["tag:relay"],
  "app": { "tailscale.com/cap/relay": [] }
}]
```

## Custom DERP map

In the policy file, add regions or drop the defaults:

```json
"derpMap": {
  "OmitDefaultRegions": false,
  "Regions": {
    "900": {
      "RegionID": 900, "RegionCode": "myderp", "RegionName": "My Custom DERP",
      "Nodes": [{ "Name": "myderp1", "RegionID": 900, "HostName": "derp.example.com" }]
    }
  }
}
```

The official map is at `https://controlplane.tailscale.com/derpmap/default`. Running your own DERP is rarely worth it:
a peer relay fixes latency with less work and keeps sharing and cross-tailnet features.

## Tailnet Lock

Every new node must be signed by a trusted device, so an unauthorized node cannot join even if the coordination
server were compromised.

- **TLK**: the Ed25519 key pair of a signing node.
- **TKA**: the local signed chain of trusted TLKs and signed node keys.
- **AUM**: a signed message that changes the trusted-key state.
- **Disablement secrets**: `tailscale lock init` prints ten; any one disables the lock and nothing else can. Store
  them safely, because losing them means recovery goes through Tailscale support.

```bash
tailscale lock init                             # on the chosen signing node
tailscale lock sign nodekey:<key> tlpub:<key>   # sign a new device
tailscale lock add tlpub:<key>                  # trust another signing key
tailscale lock remove tlpub:<key>
tailscale lock revoke-keys tlpub:<key>          # revoke a compromised key (needs co-signing)
tailscale lock status                           # state of the key authority
tailscale lock log                              # recent AUMs
tailscale lock disable <secret>                 # disable with a recovery secret
tailscale lock local-disable                    # emergency: ignore the lock on this node only
```

Constraints:

- At most 20 signing nodes; rotate TLKs no more than once a year.
- Mutually exclusive with Device Approval.
- Android can receive signatures but not sign.
- Initial trust comes from the coordination server on first use: run `tailscale lock status` on several nodes after
  `init`.

## Remote desktop (RDP, VNC, RustDesk)

Point the client at the target's MagicDNS name or tailnet address; no port forwarding is needed. Restrict access in
the policy (for example one group to `tcp:3389` on the target's tag) and turn off key expiry on always-on targets.

- **RDP**: Windows Pro, Enterprise, Education or Server with RDP enabled. Clients: Remote Desktop Connection, Windows
  App (macOS, iOS, Android), Remmina or GNOME Connections (Linux).
- **RustDesk**: no relay or ID server needed. Enable **Direct IP access** under Security (set a permanent password
  for unattended machines), then connect to the tailnet address or name.
- **VNC**: run the server on the target and connect the viewer the same way.

## Answering pattern

- **Slow or relayed**: the NAT table plus `tailscale ping` and `tailscale netcheck` ([cli.md](cli.md)) usually answer
  it; fetch the connection-types or troubleshooting page for exact criteria.
- **Peer relay**: the flag and grant above start it; fetch the page for platform notes.
- **Tailnet Lock**: always fetch the docs before enabling it for real (console steps; it is unrecoverable if the
  secrets are lost).
- **Custom DERP**: advise against it; fetch the DERP page for build steps.
- A device that cannot run Tailscale: use a subnet router ([subnet-routers.md](subnet-routers.md)).
- Client message URLs and fixes: [error-messages.md](error-messages.md).

## Current information

Base `https://tailscale.com/docs/`; append:

- `reference/connection-types`: connection type taxonomy
- `reference/device-connectivity`: device connectivity overview
- `concepts/traffic-routing-through-tailscale`: traffic routing
- `concepts/wireguard` and `concepts/tailscale-encryption`: WireGuard and the encryption model
- `reference/stun-protocol`: STUN, port mapping, NAT traversal
- `reference/wireguard-dynamic-ip`: WireGuard with dynamic IPs
- `reference/derp-servers`: DERP servers, regions, custom DERP
- `reference/troubleshooting/network-configuration/derp-routing`: DERP routing problems
- `reference/coordination-server-down`: what works when the coordination server is down
- `features/peer-relay`: peer relay setup and platforms
- `features/tailnet-lock` and `concepts/tailnet-lock-whitepaper`: Tailnet Lock
- `reference/troubleshooting`: troubleshooting hub
- `reference/troubleshooting/basic-network-troubleshooting`: first steps for any network problem
- `reference/troubleshooting/connectivity`: devices that cannot reach each other, the internet or the LAN
- `reference/troubleshooting/network-configuration`: NAT, routing, DNS, subnet and IP-conflict issues
- `reference/troubleshooting/poor-performance-internet` and `.../poor-performance-tailnet`: slow throughput
- `reference/troubleshooting/resolve-domain-names-failure`: MagicDNS and DNS failures
- `reference/troubleshooting/apple`, `windows`, `linux`, `mobile`, `cloud`: per-platform problems
- `reference/troubleshooting/network-configuration/hard-nat-issues` and `.../cgnat-conflicts`: hard NAT, 100.64/10
- `solutions/access-remote-desktops-using-windows-rdp`: RDP without exposing the PC
- `solutions/access-remote-desktops-with-rustdesk`: RustDesk without a relay server
- `use-cases/personal-or-at-home-use/access-nas-media-file-servers`: home NAS, media and file shares
- `solutions/block-ads-all-devices-anywhere-using-raspberry-pi`: network-wide ad blocking
- `solutions/set-up-dogcam`: a home camera from a phone
