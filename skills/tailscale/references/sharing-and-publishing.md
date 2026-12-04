# Sharing and publishing

CLI syntax for each feature is in [cli.md](cli.md). Enabling Serve, Funnel or a Taildrive share exposes data; the
owner turns them on.

## Taildrop: one-off file transfer

Peer to peer between your own devices; all plans, public alpha.

- Enable under **Settings > General > Send Files**. On macOS also tick Tailscale under System Settings > General >
  Login Items & Extensions > Sharing.
- Send with `tailscale file cp <file> <device>:` (CLI), "Send with Tailscale" in the macOS or Windows context menu, or
  the Share menu on iOS and Android. Receive with `tailscale file get`.
- Limits: no transfer to another user's device (even in the same tailnet) or to a tagged device; resuming fails when
  macOS or iOS is the receiver.

## Taildrive: persistent shared folders

WebDAV shares between users and devices; alpha, needs 1.64.0 or newer.

1. Enable the node attributes:

   ```json
   "nodeAttrs": [{ "target": ["autogroup:member"], "attr": ["drive:share", "drive:access"] }]
   ```

2. Grant access (`"access"` is `"rw"` or `"ro"`; list share names instead of `"*"` to restrict):

   ```json
   "grants": [{
     "src": ["group:engineering"],
     "dst": ["tag:nas"],
     "app": { "tailscale.com/cap/drive": [{ "shares": ["*"], "access": "rw" }] }
   }]
   ```

3. Share: `tailscale drive share` on Linux, the app on macOS, the folder's context menu on Windows.
4. Reach it at `/<tailnet>/<machine>/<share>` (for example `/example.com/nas-device/docs`): a network drive on macOS
   and Windows; on Linux mount the WebDAV server at `100.100.100.100:8080`; on iOS and Android use the app.

Limits: only Linux, macOS, Windows and Synology can share (iOS and Android can only access); not usable with devices
shared across tailnets.

## Serve: private publishing

`tailscale serve 3000` publishes `https://<machine-name>.<tailnet>.ts.net` to tailnet members with an automatic TLS
certificate. HTTPS must be enabled for the tailnet (the CLI prompts).

- **Identity headers**: `Tailscale-User-Login`, `Tailscale-User-Name` and `Tailscale-User-Profile-Pic` can be trusted
  only on requests that arrive through Serve. Bind the backend to loopback, close other ways in, and still authorize
  the identity yourself. Local processes sit inside the same boundary. A directly reachable backend must never trust
  them, and Funnel sends none.
- Serve follows the tailnet's access rules. One port cannot serve both Serve and Funnel.
- On macOS, serving files or directories needs the open-source CLI variant.

## Funnel: public publishing

`tailscale funnel 3000` publishes the same URL to the whole internet. The CLI walks through enabling MagicDNS, HTTPS
and the `funnel` node attribute. Beta, needs 1.38.3 or newer. DNS points at a Funnel relay that proxies TCP to your
device without decrypting it; your device ends TLS and its IP stays hidden.

- **Ports**: 443, 8443 and 10000 only; TLS only; bandwidth limits are fixed.
- **macOS**: open-source CLI variant only.
- **Let's Encrypt**: frequent certificate requests can trigger a 34-hour wait.

| | Serve | Funnel |
| --- | --- | --- |
| Audience | Tailnet members | Anyone |
| Authentication | Identity headers | None |
| Your IP | Visible to peers | Hidden behind the relay |
| Ports | Any | 443, 8443, 10000 |

## Worked examples

- Let teammates preview a laptop web app privately:
  <https://tailscale.com/docs/use-cases/application-testing/share-local-dev-server-with-team>
- Put a local dev server on the internet (demo, webhook):
  <https://tailscale.com/docs/use-cases/application-testing/share-local-dev-server-with-internet>
- Host a game server for friends without a public IP:
  <https://tailscale.com/docs/use-cases/personal-or-at-home-use/share-private-game-server>
- Run a private Minecraft server: <https://tailscale.com/docs/solutions/set-up-minecraft>
- Code from an iPad (VS Code, code-server): <https://tailscale.com/docs/solutions/code-on-ipad-vscode-caddy-code-server>
- Reach a home or lab inference server (Ollama, LM Studio):
  <https://tailscale.com/docs/use-cases/ai-infrastructure-access/connect-inference-servers>
- Private access to an AI training cluster:
  <https://tailscale.com/docs/use-cases/ai-infrastructure-access/secure-ai-training-cluster>
