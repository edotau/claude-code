# Subnet routers

A subnet router is a tailnet device that forwards traffic to a network whose machines do not run Tailscale
(printers, IoT, a managed database, a whole VPC). Devices behind it do not count toward the plan's device limit.
This harness never advertises or approves routes; the owner does.

## Setup

### IP forwarding (Linux)

Exit nodes need it too. macOS forwards automatically once it advertises routes.

```bash
echo 'net.ipv4.ip_forward = 1' | sudo tee -a /etc/sysctl.d/99-tailscale.conf
echo 'net.ipv6.conf.all.forwarding = 1' | sudo tee -a /etc/sysctl.d/99-tailscale.conf
sudo sysctl -p /etc/sysctl.d/99-tailscale.conf
firewall-cmd --permanent --add-masquerade   # only when firewalld is in use
```

### Advertise, approve, allow, accept

1. On a device inside the target network: `sudo tailscale set --advertise-routes=192.168.1.0/24,10.0.0.0/16`
   (no `sudo` in Windows PowerShell). IPv4 and IPv6 both work, except Apple TV (IPv4 only). Android: app > Settings >
   Subnet routing > Add route.
2. Approve: **Machines**, the device with the **Subnets** badge, **Subnets > Edit**, approve, **Save**. Skipped when
   `autoApprovers` covers the route.
3. If the default policy was edited, allow access:

   ```json
   "grants": [{ "src": ["group:dev"], "dst": ["192.168.1.0/24"], "ip": ["*:*"] }]
   ```

4. Linux clients opt in with `sudo tailscale set --accept-routes`; macOS, Windows, iOS and Android accept routes
   automatically.
5. Check: ping the router's tailnet address (`tailscale ip -4` on it), then a machine behind it.

## Advanced

- **High availability**: two routers advertising the same routes fail over automatically.
- **Overlapping routes** use the longest prefix (router A `10.0.0.0/16`, router B `10.0.0.0/24`: `10.0.0.5` goes to
  B, `10.0.1.5` to A). There is no fallback to the broader route when the narrower router goes offline, so have each
  router advertise both prefixes.
- **Source NAT** is on by default on Linux, so devices behind the router see the router's address. Turn it off with
  `tailscale up --snat-subnet-routes=false` (Linux); then those devices need a return route for `100.64.0.0/10` via
  the router.
- **DNS for subnet resources**: configure split DNS on the admin console's **DNS** page.

## Worked example

Reach a printer, camera or home subnet that cannot run Tailscale:
<https://tailscale.com/docs/use-cases/personal-or-at-home-use/access-devices-without-tailscale>
