# tsnet: Tailscale inside a Go program

`tsnet` lets a Go program join a tailnet as its own device, with its own tailnet address, MagicDNS name and policy
identity. It is a networking library: tailnet listeners for TCP, TLS, UDP and SSH, outbound `Dial` and `HTTPClient`,
and the full LocalAPI. Uses: several services on one host with separate identities, client-only programs, ephemeral
workers (`Server.Ephemeral = true`), and fronting a non-Go backend as a Tailscale Service.

This is for Go programs you write. The harness binary does not embed tsnet (SKILL.md, "What the harness never does").
For other languages run `tailscaled`, often as a sidecar.

## Model

A `tsnet.Server` is one tailnet node. Set its fields (hostname, auth, state directory, tags), then call `Start()`, or
call `Listen()`, `HTTPClient()` or `LocalClient()`, which start it implicitly. Each `Server` has its own state
directory (default: a `tsnet-<binary>` folder under the OS user config dir); several `Server`s in one process give
several identities, each with a distinct `Dir`. Listeners are ordinary `net.Listener`s, so `net/http`, gRPC and raw
TCP work.

There is no sign-in step for callers: the WireGuard tunnel is the identity. `lc.WhoIs(ctx, r.RemoteAddr)` resolves
the peer to a tailnet user, node and capability map, which is the basis for authorization.

## Hello, tsnet

```go
package main

import (
	"fmt"
	"html"
	"log"
	"net/http"

	"tailscale.com/tsnet"
)

func main() {
	srv := new(tsnet.Server)
	srv.Hostname = "tshello"
	defer srv.Close()

	ln, err := srv.Listen("tcp", ":80")
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()

	lc, err := srv.LocalClient()
	if err != nil {
		log.Fatal(err)
	}

	log.Fatal(http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, err := lc.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprintf(w, "Hello, %s", html.EscapeString(who.UserProfile.LoginName))
	})))
}
```

After `go get tailscale.com/tsnet` and `go run .`, the first run logs a login URL; then `curl http://tshello` from a
tailnet device. `srv.ListenTLS("tcp", ":443")` serves HTTPS with an auto-provisioned certificate, and
`srv.ListenFunnel("tcp", ":443")` also exposes the service publicly.

## Authenticating the program to the tailnet

| Method | Set with | Use when |
| --- | --- | --- |
| Interactive URL | nothing set | Local development |
| Auth key | `Server.AuthKey` or `TS_AUTHKEY` | Most servers and containers |
| OAuth client | `Server.ClientSecret` + `Server.AdvertiseTags`, or `TS_CLIENT_SECRET` | Fleets: scoped, rotatable |
| Workload identity (OIDC) | `Server.ClientID`, `Server.IDToken`, tags (or `TS_CLIENT_ID`, `TS_ID_TOKEN`) | No secret |

Precedence: `Server.AuthKey`, then `TS_AUTHKEY`, then the legacy `TS_AUTH_KEY`. OAuth and workload identity require
`Server.AdvertiseTags`, because the minted key is tag-scoped; an untagged node cannot be created this way. The OAuth
client needs the `auth_keys` write scope, and tsnet trades the secret for a short-lived auth key on every `Start`.
Keep secrets in the vault or the environment, never in source.

For a long-running server, tag it (for example `tag:myapp`) and do not mark the key ephemeral. For short-lived
workers set `Server.Ephemeral = true`; the device is removed after it disconnects.

### Workload identity

Not linked in by default: without this blank import tsnet silently ignores `ClientID`, `IDToken` and `Audience` and
tries the next method.

```go
import _ "tailscale.com/feature/identityfederation"
```

Instead of `IDToken`, set `Server.Audience` (or `TS_AUDIENCE`) and tsnet asks the cloud provider for the token.

### State directory

State (machine key, node key, peers) lives in `Server.Dir`, which must already exist. Set it when running as a service
or in a container. Losing it registers a new device on the next start, so mount a persistent volume (also for any
application database). After the first auth-key start, restarts reconnect without the key.

### Worth setting

- `hostinfo.SetApp("myapp")` before `Start()` names the app in the admin console.
- `srv.Logf = func(string, ...any) {}` silences the default logging.
- `srv.Up(ctx)` after `Start()` blocks until online; call it before `LocalClient.Status` or serving.
- `srv.ControlURL` (or `TS_CONTROL_URL`) selects a self-hosted coordination server.

## Access through the tailnet policy

The policy governs the node like any device. Tag it and write grants against the tag, both for who reaches the
program and for what it reaches ([access-control.md](access-control.md)). With an auth key, pick the tag when
creating it; an OAuth client owns the tag implicitly.

```json
{ "tagOwners": { "tag:myapp": ["autogroup:admin"] } }
```

### Application-level access with capability grants

For app-level roles (admin or read-only, per team), do not hard-code users. Grant a custom capability
(`tailscale.com/cap/<yourapp>`) and read it from `WhoIs(...).CapMap`, so operators change roles in the policy file.

```json
{
  "grants": [{
    "src": ["group:myapp-admins"],
    "dst": ["tag:myapp"],
    "app": { "tailscale.com/cap/myapp": [{ "admin": true }] }
  }]
}
```

```go
const peerCapName = "tailscale.com/cap/myapp"

type myCaps struct {
	Admin bool `json:"admin"`
}

func currentUser(ctx context.Context, lc *local.Client, remoteAddr string) (login string, isAdmin bool, err error) {
	who, err := lc.WhoIs(ctx, remoteAddr)
	if err != nil {
		return "", false, err
	}
	caps, _ := tailcfg.UnmarshalCapJSON[myCaps](who.CapMap, peerCapName)
	for _, c := range caps {
		isAdmin = isAdmin || c.Admin
	}
	return who.UserProfile.LoginName, isAdmin, nil
}
```

Imports: `tailscale.com/client/local` and `tailscale.com/tailcfg`. For a tagged caller (another tsnet service)
`LoginName` is `"tagged-devices"`, not an email; handle that for machine-to-machine checks and grant capabilities to
the calling tag the same way.

## HTTPS, Funnel and Tailscale Services

`ListenTLS` needs HTTPS enabled for the tailnet (admin console, DNS, HTTPS). Check at startup:

```go
status, _ := lc.Status(ctx)
httpsAvailable := status.Self.HasCap(tailcfg.CapabilityHTTPS) && len(srv.CertDomains()) > 0
```

If it is unavailable, fall back to `Listen` on :80 or fail with a clear error. With HTTPS, redirect :80 to :443 and
send HSTS. `tsnet.FunnelOnly()` makes a public-only Funnel listener:

```go
publicLn, _ := srv.ListenFunnel("tcp", ":443", tsnet.FunnelOnly())
privateLn, _ := srv.ListenTLS("tcp", ":443")
```

Funnel needs the `funnel` node attribute ([sharing-and-publishing.md](sharing-and-publishing.md)).

`Server.ListenService("svc:name", tsnet.ServiceModeHTTP{HTTPS: true, Port: 443})` registers a Tailscale Service: a
stable virtual hostname and address served by one or more tsnet processes, suited to ephemeral hosts (fly.io, Cloud
Run, Kubernetes pods) where node identities churn. It needs clients on 1.86.0 or newer, a tagged node, a service
definition and an auto-approver:

```json
{
  "tagOwners":     { "tag:myapp": ["autogroup:admin"] },
  "autoApprovers": { "services": { "svc:myapp": ["tag:myapp"] } }
}
```

- An untagged node gets `tsnet.ErrUntaggedServiceHost`; report it as an operator error.
- The service proxy adds identity headers (`Tailscale-User-Login`, `X-Forwarded-For`) on loopback connections. Trust
  them only when the immediate `RemoteAddr` is loopback, and still authorize through `WhoIs` on the forwarded address.
- Call `ListenService` once per port. The listener carries the service `FQDN`; to front a non-Go backend, serve a
  reverse proxy on it:

```go
ln, _ := srv.ListenService("svc:my-service", tsnet.ServiceModeHTTP{HTTPS: true, Port: 443})
log.Printf("Listening on https://%v\n", ln.FQDN)
log.Fatal(http.Serve(ln, httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "1.2.3.4:80"})))
```

## Server methods

| Method | Purpose |
| --- | --- |
| `Listen(network, addr)` | Plain `net.Listener` on the tailnet |
| `ListenTLS(network, addr)` | TLS with an auto-provisioned certificate |
| `ListenFunnel(network, addr, opts...)` | Public through Funnel; `tsnet.FunnelOnly()` for public only |
| `ListenService(svc, mode)` | Tailscale Service: stable identity across replicas |
| `ListenSSH(addr)` | SSH listener with peer identity; needs `_ "tailscale.com/feature/ssh"` or it errors |
| `ListenPacket(network, addr)` | UDP; address needs an explicit IP from `TailscaleIPs()` |
| `Dial(ctx, network, addr)` | Outgoing connection from inside the tailnet |
| `HTTPClient()` | `*http.Client` routed through the tailnet |
| `LocalClient()` | Embedded `tailscaled` client: `WhoIs`, `GetCertificate`, `Status` and more |
| `TailscaleIPs()`, `Up(ctx)`, `CertDomains()` | Own addresses, wait until online, domains with certificates |
| `Start()`, `Close()` | Lifecycle; always defer `Close` |

## Production checklist

1. Tag the node, so it stays out of personal device lists and its policy is writable.
2. Persist `Server.Dir` and any application database; otherwise every restart is a new device.
3. Use OAuth or workload identity for fleets; static auth keys rotate poorly.
4. Authorize from `CapMap`, not from hard-coded user lists.
5. Check `HasCap(tailcfg.CapabilityHTTPS)` and `CertDomains()` before serving TLS.
6. On ephemeral hosts prefer `ListenService`.
7. Defer `srv.Close()` so the device disconnects cleanly.

## Current information

- Overview: <https://tailscale.com/docs/features/tsnet>
- Hello tsnet: <https://tailscale.com/docs/features/tsnet/how-to/create-basic-tsnet-app>
- Register a Tailscale Service: <https://tailscale.com/docs/features/tsnet/how-to/register-service>
- `tsnet.Server` fields and methods (source of truth): <https://tailscale.com/docs/reference/tsnet-server-api>
- Auth keys: <https://tailscale.com/docs/features/access-control/auth-keys>
- OAuth clients: <https://tailscale.com/docs/features/oauth-clients>
- Workload identity: <https://tailscale.com/docs/features/workload-identity-federation>
- Userspace networking: <https://tailscale.com/docs/concepts/userspace-networking>
- Go package docs: <https://pkg.go.dev/tailscale.com/tsnet>
