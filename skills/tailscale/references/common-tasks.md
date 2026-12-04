# Common tasks

## MagicDNS

- On by default for tailnets created after 20 October 2022; older tailnets enable it under **DNS** in the admin
  console.
- A device's full name is `<machine-name>.<tailnet-name>.ts.net`; the short name works through the automatic search
  domain. A device shared in from another tailnet needs the full name.
- Some macOS tools (`host`, `nslookup`) skip the system resolver and cannot resolve MagicDNS names; use `ping`, `dig`
  or `tailscale dns query <name>`.

## Tailscale SSH

Server: `tailscale set --ssh`. Client: `ssh user@machine-name` (or `tailscale ssh user@machine-name`). Existing SSH
configuration and keys stay untouched.

- **Server platforms**: Linux; macOS only with the open-source `tailscaled` variant, not the App Store or standalone
  GUI. Any platform can be a client.
- **Access**: the policy file's `"ssh"` section, including check mode: [access-control.md](access-control.md).
- **Session recording**: set up in the admin console.
- A machine without Tailscale SSH still accepts plain `ssh` to its MagicDNS name if its `sshd` runs.

## Auth keys

For headless setup, create a key under **Settings > Keys**, then `sudo tailscale up --auth-key=tskey-auth-xxxxx`.
Keys can be reusable or single-use, **ephemeral** (the device disappears when offline), **pre-approved** and
**tagged**. Creating them through the API: [api.md](api.md). Never paste a key into a file under version control.

## Key expiry

A device key expires after 180 days and the device must sign in again. Disable expiry per device from the Machines
page (device menu, **Disable key expiry**); tagged devices have expiry off by default. For long-running servers,
disable expiry or use tagged auth keys.
