# Exit nodes

An exit node carries all of a client's non-tailnet internet traffic. A subnet router is different: it reaches
specific private networks ([subnet-routers.md](subnet-routers.md)). This harness never sets an exit node; it only
reports one that is already active.

## Requirements

- Tailscale 1.20 or newer on both the exit node and the client.
- The exit node runs Linux, macOS, Windows, Android or tvOS, and the policy must allow it (the default policy does).

## Run an exit node

| Platform | How | Notes |
| --- | --- | --- |
| Linux (best) | Turn on IP forwarding, then `tailscale set --advertise-exit-node` as root | Kernel routing |
| macOS | Menu bar: **Exit Node > Run Exit Node** | Userspace routing; keep the Mac awake |
| Windows | Tray: **Exit node > Run exit node** | Userspace; enable "Run Unattended"; keep awake |
| Android | App: **Exit Node > Run as exit node** | Userspace; heavy on battery, keep it charging |

An admin then approves the node: **Machines**, the device with the **Exit Node** badge, menu > **Edit route
settings** > **Use as exit node**. An `autoApprovers` entry skips the step.

## Use an exit node

```bash
sudo tailscale set --exit-node=<exit-node-ip>
sudo tailscale set --exit-node=<exit-node-ip> --exit-node-allow-lan-access=true   # keep local network access
sudo tailscale set --exit-node=                                                   # stop using it
tailscale exit-node list                                                          # what the tailnet offers
tailscale exit-node suggest                                                       # best by location and latency
```

GUI: macOS menu > **Exit Nodes**; Windows tray > **Use exit node**; iOS and Android app > **Exit Node**. Local network
access is blocked by default; keep it with `--exit-node-allow-lan-access=true` or the app's "Allow Local Network
Access" toggle.

## Notes

- MDM can force exit node use on managed devices.
- Enterprise plans can log exit node destinations under **Logs > Network flow logs** (log streaming must be set up).
- Linux VMs on GCP have a known issue; check the Tailscale docs for the workaround.
- Do not point an exit node at a route that loops back through the same network; a loop once broke a provider
  connection.

## Worked examples

| The user wants to... | Fetch under `https://tailscale.com/docs/` |
| --- | --- |
| Test an app as users in other countries see it | `use-cases/application-testing/geo-specific-testing` |
| Protect browsing on untrusted Wi-Fi through their own device | `solutions/secure-traffic-public-wifi-appletv` |
