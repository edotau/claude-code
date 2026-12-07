# Remote devices (Tailscale pairing)

`claude-code remote devices --serve|--list|--revoke` (`internal/agents/devices.go`) wires these packages. It has no alternate
transport, embedded tailnet node, loopback listener, discovery service, or
remote execution API.

## Host integration

- `server.New(ctx, Config)` obtains the bind address solely from `tailscale ip
  -4` and binds immediately. `Port: 0` selects a free port on that address. Call
  `Serve(ctx)` to serve and `Close()` when abandoning a server.
- `Server.MintPairing()` returns a schema-1 challenge with a five-minute expiry
  and a `PairURI` suitable for a QR encoder. Display it locally as a credential,
  never in logs. Minting invalidates the previous challenge.
- `Config.Sessions` supplies the current read-only session snapshot. With no
  source, the snapshot is empty. Supply the application's vault-aware
  `redact.Scrubber` through `Config.Scrubber`; built-in token masking runs even
  when no scrubber is supplied. No raw agent output, prompt, environment, or
  file content is carried.
- After updating the snapshot source, call `Server.Publish(SessionStatus)` to
  push a status change. Use increasing `UpdatedAt` values for a session. A
  terminal dispatch status becomes a `done` event.
- `Server.Revoke(DeviceID)` and `devices.Store.List()` are local operations, not
  HTTP routes. Open a store with `devices.Open(StateDir)`; an empty path
  resolves through `paths.StateDir()`.

## Wire surface

All messages use `schema: 1`. All requests are admitted by `WhoIs` on the actual
socket peer, never proxy headers. The numeric host and port in the pairing link
must match the HTTP Host header. Cross-origin requests are rejected.

| Route                                               | Credential                                             | Result                                                      |
| --------------------------------------------------- | ------------------------------------------------------ | ----------------------------------------------------------- |
| `GET /`, `GET /pair`, `GET /app.js`, `GET /app.css` | Tailscale identity                                     | Credential-free embedded assets                             |
| `POST /pair`                                        | Tailscale identity plus one-time token in `PairAccept` | `PairResult`, containing this device's bearer once          |
| `GET /v1/status`                                    | Tailscale identity plus paired bearer                  | `Status` with the caller's device view and session snapshot |
| `GET /v1/device`                                    | Tailscale identity plus paired bearer                  | Caller's `DeviceRegistration`, never its hash               |
| `GET /v1/events`                                    | Tailscale identity plus paired bearer                  | SSE `snapshot`, `status`, and `done` messages               |

Bootstrap intentionally lives at `POST /pair`, outside `/v1`: no API route has
an exemption from paired-bearer admission. There is no remote mint, list,
revoke, command, or arbitrary handler route. API methods other than GET are
refused. Static assets also support HEAD.

The caller's stable Tailscale node id and numeric user id must both match the
registry entry. Tagged nodes have an empty user id and still need a redeemed
challenge and paired token; changing a node's ownership invalidates its existing
grant. Pairing is authorized by possession of the host-issued one-time
credential, not same-user status alone. The CLI identity's node address must
exactly match the socket peer; routed subnet addresses are not identities.

SSE sends a fresh snapshot on each connection, not historical replay. Buffers
hold at most 32 events per client; slow clients disconnect and resnapshot. Every
event write rechecks revocation, and idle streams renew both WhoIs and bearer
admission every 15 seconds. Each write has a ten-second deadline.

## Credentials and state

- Pairing credentials are `ccp_` plus 128 random bits; paired bearers are `ccd_`
  plus 256 random bits.
- Only the active challenge hash and expiry are retained in memory. Restarting
  invalidates the challenge.
- `<StateDir>/devices/devices.json` has schema 1 and stores device metadata plus
  SHA-256 token hashes. Mutations use `fsx.WriteAtomic` with mode 0600 under a
  private 0700 directory and a separate advisory lock inode. Reads reload the
  document under the same lock, so revocations and concurrent writers across
  processes are not lost. Registry locking supports Unix hosts; other platforms
  return an explicit error rather than writing without a lock.
- Revocation is irreversible for a device id or verifier. Pairing again creates
  a fresh id and token. `LastSeen` writes are coalesced to at most one per
  minute; each admission still reads the current registry.
- The link keeps the pairing token in its fragment. The page removes that
  fragment before redemption and holds the paired bearer only in memory. It
  never uses local storage, cookies, external assets, or third-party scripts.
  Reloading or closing the page requires a fresh pairing link. Requests use
  bearer headers, including SSE via fetch.
- HTTP runs inside Tailscale's encrypted transport. This minimal page has no
  service worker, Web Push, or remote controls; its only mutation is redeeming
  the pairing challenge.
