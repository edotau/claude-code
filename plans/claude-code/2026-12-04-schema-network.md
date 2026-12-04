# Plan: Network schema (servers, endpoints, devices, pairing, remote protocol, phone)

Suggested slug: schema-network

Date: 2026-12-04. Snapshot: `16d159845` (line numbers drift; type and function names are the contract).

Status: nice to have (owner, 2026-12-04); Tailscale is the transport and the non-Tailscale fallback in this file is void. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Intended home: `~/.claude/plans/claude-code/2026-12-04-schema-network.md`. Written here because plan mode permits
edits to this one file only; move it without changes.

Design only. No code changes, no tasks yet (approval stop 1 covers sections 1–7 and the decisions in section 7).
Paths are relative to `/Users/edotau/.claude/`; `I/` = `internal/`.

## Context

**Goal.** Owner, 2026-12-04: "we're crossing into servers ... the network piece is next"; "a potential draft from
earlier about Orca's pairing across networks; they also talk about Tailscale which we also have"; "I'd really
consider the mobile pairing option as well as consider many other implementations but limited to what we can do in
golang"; "I want to know every schema and type value to be defined and that I can follow through a DAG"; "what
Markdown or YAML you would consider and why"; "one schema all the way through, no leaking of envs, creds, wrong
tool". opencode is "a programmable agent server". `coworker` is retired and appears nowhere below.

**Settled, not reopened.** `plans/claude-code/2026-12-04-pairing.md` D1–D7: one listener package
`I/remote/network/pair/`; HTTP JSON plus Server-Sent Events; levels `tailnet` (default), `cached`, `always` via
vault env `PAIR_AUTH` and `--auth`; loopback clients use the router secret or a session token; tagged nodes may
redeem a code; scopes `view` and `drive`, fixed at pairing; bind this node's tailnet IPs and identify by `whois` on
the connection. Admission at the socket is credential checking, not a restriction (D2). Decisions here continue the
numbering at D8.

**Out of scope.** A relay we operate (section 5 shows the one case only a relay reaches; the owner has not asked for
it). Driving an interactive TUI keystroke by keystroke (`network remote` tmux attach does that). Widening the model
proxy's loopback binding. Any change to tool, hook or agent permissions (R40).

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| Nothing the harness runs binds a non-loopback address | Holds | every `Listen` call is `127.0.0.1`, `::1` or `unix`: `I/proxy/server/serve.go:71-84`, `scoped.go:37`, `I/proxy/mask.go:83`, `I/agent/live.go:428`, `I/remote/egress/tunnel.go:182`, `I/routing/databricks/oauth/oauth.go:338-346`, `I/lanes/seed/port.go:25`; `opencode serve --hostname 127.0.0.1 --port 0` (`I/driver/opencode/plugin.go:560`) |
| Listeners share one typed description | **Wrong** | only `proxy.State` (`I/proxy/daemon.go:47`), `proxy.Scope` (`scope.go:21`) and `proxyteam.Team` (`proxyteam.go:76`) are typed; the mask socket, live socket, opencode servers, OAuth callback and clip bridge are constants and argv literals |
| Every listener leaves a runtime record | **Wrong** | registered: `router-runtime` (`daemon.go:442`), `proxy-scope` (`scope.go:42`). `egress.Tunnel{host,port,pid}` is written with no `schema` key and no registration (`tunnel.go:27,143`). The opencode pool is memory only (`lease.go:78` "all memory"). The live socket's existence is its record (`live.go:228`) |
| Something identifies this machine | **Wrong** | `os.Hostname()` stamped on events (`I/agent/wire/event.go:99`); `proxy.ConfigID()` = sha256 of the config dir path (`daemon.go:339`), so it names a directory; a random `vault_id` salts the vault key (`I/platform/vault/key.go:379`); Tailscale gives `Local.ID`, `NodeKey`, `DNSName`, `LoginName` (`I/remote/tailscale/cli.go:67-83`) only when Tailscale runs. No machine-id file |
| A device or peer registry exists | **Wrong** | none; "pair" in code is the two warm opencode servers (`pairSize = 2`, `lease.go:43`); `agent.Hub` is the opencode provider ladder (`I/agent/roster.go:125`), not networking |
| The harness can map a connection to a tailnet user | **Wrong** (as the pairing plan found) | `git grep -i whois -- internal` is empty; `localAPI(ctx, method, path, body)` exists (`I/remote/tailscale/localapi.go:100`) and reaches the macOS app's TCP port with its token or a unix socket (`:59-92`) |
| Same-user online tailnet peers are listable | Holds | `OwnerHosts` (`I/remote/tailscale/host.go:210`), `peer.SameUser` false for tagged nodes (`cli.go:53-54`) |
| A hashed, revocable token mechanism exists | Holds | `MintClientToken` / `RevokeClientToken` (`I/proxy/server/clienttokens.go:38,55`): 32 random bytes, `cck_` prefix, SHA-256 sealed in the vault, reload on vault change |
| A client token must not be reused as a device token | Holds | `authorized` accepts any vault client hash on the model routes (`I/proxy/server/handlers.go:344-350`); a phone holding one could call models |
| A dispatch already runs on another machine with typed framing | Holds | overlay `host`: `remoteEngine` runs `claude-code agents dispatch --format stream-json --stdin-framed` over ssh (`I/agent/remote.go:39,90`), prompt on stdin NUL-terminated (`:268`), `wire.Event` lines back, the far side uses its own vault; no version check, no reconnect |
| `host` and `remote` mean different things | Holds | `host` = where the run executes (ssh); `remote` = egress only, sets `HARNESS_EGRESS_HOST` (`I/agent/launcher.go:479-488`, `I/remote/egress/egress.go:21`); both together are refused unless `host` is this machine (`I/routing/agentconfig/overlay_check.go:99`) |
| A turn can be delivered to a held session at once | Holds | live socket: one `wire.LiveRequest{schema,prompt}` line, then `wire.Event` lines (`I/agent/wire/envelope.go:529`, `I/agent/live.go:513-545`); 0600 socket plus peer-uid check; at most 4 sessions (`live.go:33`) |
| A posted chat message reaches a session at once | **Wrong** | stored, delivered at the next prompt or session boundary (pairing plan Risks; `I/dev/worktree/msg.go:88`) |
| An opencode lease can be handed to another machine | **Wrong** | `LeaseReply` carries a loopback `Base` and the server `Password` (`I/proxy/lease.go:26-34`); the lease route takes the router secret only (`I/proxy/server/lease.go:21-36`) |
| A websocket, QR, Web Push or tsnet module is linked | **Wrong** | `go.mod`: `github.com/coder/websocket` indirect only (line 25); none of the others |
| Outbound text can be masked with the vault's values | Holds | mask socket `state/harness/run/mask.sock`, `POST /mask` (`I/platform/redact/shared.go:190-198`, `I/proxy/mask.go:158`) |
| Corporate CA and egress settings are typed | **Wrong** | env strings: `PKI_URL`, `PKI_ROOT_SHA256`, `PKI_ROOT_PATTERN`, `PKI_ISSUING_PATTERN`, `PKI_USER_AGENT` (`I/remote/network/pki/pki.go:32-36`); `CORP_SITES` as `name=nameserver=nexus_url,…` (`pki/env.go:14-19`) |

**Approaches.**

- DECISION: one listener description (`ServerSpec`) and one runtime record shape (`ServerRuntime`) for every
  listener, registered the way `schemas.Register` registers formats. Existing files keep their paths.
  Rejected: a new `state/harness/servers/` directory replacing `proxy.json` and the scope files (D15).
- DECISION: the remote protocol is the pairing plan's (`POST /v1/rpc`, `GET /v1/events`), extended by methods and
  one scope; it carries the sibling catalogs' types (`Trace`, `DispatchID`, `Message`, `Gate`, `Completion`,
  `Inventory`, `Reach`) unchanged. Rejected: a second message, gate or status vocabulary for the wire.
- DECISION: a machine is named once (`MachineRef`) and reached through an ordered list of links (`rpc` over the
  tailnet, then `ssh`); overlay `host` keeps its meaning and gains the first link. No new overlay key (R36).
  Rejected: a `peer` overlay key beside `host` (D11).
- DECISION: remote work runs with the far machine's own vault, inventory and opencode pool. Credentials, env
  values and lease passwords never cross; route names and capability ids do. Rejected: exposing a leased opencode
  server's base URL and password to another machine.
- DECISION: a phone is a browser client of the same listener with scope `answer`. Rejected: a native app; a
  separate phone API.

## 1. Type catalog

Notation: `field  GoType  req|opt — meaning`. JSON keys are snake_case. Every id is `type X string` with
`Parse*`, `Validate`, `String`. Timestamps are `time.Time`, RFC3339 UTC. Every persisted document's first key is
`schema` (int). `stamp` = `20060102T150405.000` UTC, the format dispatch ids already use.

Packages: `I/platform/servers` (stdlib only: `ServerSpec`, `ServerRuntime`, `Endpoint`, enums; importable by
`proxy`, `agent`, `driver/opencode`, `remote`); `I/remote/network/pair` (listener and client);
`I/remote/network/pair/proto` (stdlib plus `platform/orch` and `routing/route`: every wire type, so `cli` and
`agent` import the protocol without the server).

Names already taken by sibling catalogs and therefore not reused here: `Transport` (the access catalog's T41 MCP
transport `stdio|http|sse`; the orchestration catalog's `wire.Transport` on the envelope), `Capability` /
`CapabilityID` (what an agent may use), `Scope` inside `contract` (`contract.Scope`), `Claim`, `Run`. This catalog
uses `LinkKind`, `Feature` and the package-qualified `pair.Scope`.

### 1.1 Ids

| Type | Format | Example | Parent reference | Replaces |
| --- | --- | --- | --- | --- |
| `servers.MachineID` | `mach-` + 16 lower hex = first 8 bytes of SHA-256 of the machine's Ed25519 public key (D8) | `mach-3f9a1c04b7e25d60` | root | `os.Hostname()` on `wire.Event.Host`; `Record.Host`; `proxy.ConfigID()` used as identity |
| `servers.ServerKind` | enum, §1.2 | `proxy` | — | package-private constants |
| `servers.ServerID` | `<ServerKind>` for a singleton, else `<ServerKind>:<instance>`; instance is the id the server already has | `proxy`, `proxy-scope:review@w3`, `live:20261204T081502.117-codex`, `opencode:lease-a1`, `mcp:harness`, `pair` | field `machine MachineID` | `scopes/<team>@<id>` file stem, `slot.tag`, live socket file name |
| `pair.DeviceID` | `dev-` + 8 lower hex, minted by the host when it first records a client | `dev-7ab3e655` | field `host MachineID` (the record lives on the host) | none |
| `pair.PeerName` | `^[a-z0-9][a-z0-9-]{0,31}$` (the rule `clientTokenName` uses, `clienttokens.go:26`); chosen on the client | `host-b` | field `machine MachineID` | `--host` values, `CLAUDE_REMOTE_HOST` entries when they name a paired machine |
| `pair.OfferID` | `offer-<stamp>-<6hex>` | `offer-20261204T091500.000-4c1d9e` | field `host MachineID` | none |
| `pair.ConnID` | `conn-<stamp>-<4hex>` | `conn-20261204T091733.412-9f3a` | fields `device DeviceID`, `server ServerID` | none |
| `proto.RequestID` | client-chosen, `^[A-Za-z0-9._-]{8,64}$`; unique per device; the dedup key is `(DeviceID, RequestID)` | `r-20261204T091801.220-b7c1` | the calling device | none (pairing plan Phase 4 "client request id") |
| `proto.ApprovalID` | `<ApprovalKind>:<subject id>` | `gate:2026-12-04-pairing#D9`, `question:plan-net#14`, `conn:conn-20261204T091733.412-9f3a` | embeds its subject (`GateID`, `MessageID`, `ConnID` — all immutable) | none |
| `proto.Cursor` | `c1.` + base64url of a JSON object `{"<source>": <offset>}`; sources `d:<DispatchID>` (offset = `wire.Event.seq`), `m:<ChatName>` (`Message.seq`), `r:<RunID>` (`Transition.seq`), `a` (approval log seq) | `c1.eyJkOjIwMjYxMjA0VDA4MTUwMi4xMTctY29kZXgiOjQxLCJhIjo3fQ` | — | pairing plan "cursor = source+offset" |
| Imported unchanged | `DispatchID`, `RunID`, `OrderKey`, `StageKey`, `StepKey`, `GateID`, `MessageID`, `ChatName` (orchestration §1.1); `ProfileID`, `RouteID`, `SecretName`, `EnvName`, `TokenID` (access §1.1); `session.ID` (memory and hooks §1.1) | | | |

A dispatch id is unique on one machine only. Across machines a dispatch is named `<MachineID>/<DispatchID>`;
`Trace` gains one optional field `machine MachineID` (empty = this machine) so every sibling record that embeds
`Trace` can point at remote work with no second id type (D16).

Secrets are not ids and are never stored in clear on the side that verifies them:

| Secret | Format | Lives | Verifier holds |
| --- | --- | --- | --- |
| `PairingCode` | `ccp_` + 32 lower hex (128 bits, single use) | the printed link or QR until redeemed | SHA-256 in the offer record |
| `DeviceToken` | `ccd_` + 64 lower hex | client: vault secret `PAIR_PEER_<NAME>` (a harness machine) or an `HttpOnly` cookie (a browser) | SHA-256 in the vault as `PAIR_DEVICE_<DEVICEID>` |
| Machine key | Ed25519 private key | vault secret `PAIR_MACHINE_KEY`; never leaves the machine | peers hold only the `MachineID` and public key |
| VAPID key | P-256 private key | vault secret `PAIR_VAPID_KEY` | push services hold the public key |

None of the vault names starts with `HARNESS_` (`rules/principles.md` → Search before naming). The three prefixes
`ccp_`, `ccd_` and the existing `cct_`, `cck_` are registered with the redactor (`I/platform/redact`).

### 1.2 Enums (every value)

| Enum | Values and meaning | Replaces |
| --- | --- | --- |
| `servers.ServerKind` | `proxy` the shared model proxy daemon · `proxy-scope` a scoped proxy (phase, ask or standing) · `mask` the secret-masking socket · `live` a held agent session's socket · `opencode` one `opencode serve` process (warm slot or cold gate) · `mcp` a stdio MCP server we serve · `pair` the pairing listener · `egress` an ssh SOCKS5 tunnel · `oauth-callback` a login's loopback callback · `clip` the macOS clipboard bridge socket | none |
| `servers.LinkKind` | `loopback` TCP on `127.0.0.1`/`::1` · `unix` a socket file · `stdio` the pipes of a spawned child · `tailnet` TCP on this node's tailnet addresses · `lan` TCP on a private-range address (needs TLS and a pinned key; reserved, not built) · `ssh` a command's stdio carried by the system `ssh` · `relay` a third machine both sides dial (reserved, not built) | none; the brief's "Endpoint / Transport" |
| `servers.Proto` | `http` request/response JSON · `http+sse` the same plus an event stream · `ndjson` one request line then event lines · `mcp` JSON-RPC 2.0 as MCP (newest served `2025-11-25`, `I/platform/mcpstdio/mcpstdio.go:18`; also accepted `2024-11-05`, `2025-03-26`, `2025-06-18`, `:83`) · `socks5` · `opencode` opencode's REST plus `/api/event` SSE | none |
| `servers.AuthMethod` | `loopback_host` the `Host` header names loopback (`serveGate`) · `router_secret` the machine-wide secret · `session_token` a `cct_` token · `client_token` a `cck_` token · `peer_uid` the unix peer has this uid · `file_mode` a 0600 socket in a 0700 directory · `basic_password` a per-server random password · `parent` whoever spawned the child · `sshd` the far `sshd` authenticated the user · `tailnet_whois` LocalAPI `whois` on the remote address names a node and its user · `device_token` a `ccd_` token · `host_approval` the host approved this connection · `pinned_key` the peer proved the key its `MachineID` hashes (reserved) · `none` | access catalog T24 `ProxyTokenKind` gains `device` (the fourth kind; accepted only by the pair listener) |
| `servers.Lifetime` | `daemon` outlives its starter, restarted on demand · `process` lives and dies with one process that also does other work · `leased` kept warm and handed out per use · `oneshot` serves one exchange and closes · `on_demand` started by the OS when a client connects | maps from `proxyteam.Lifetime` (`shared`→`daemon`, `standing`→`daemon`, `phase`→`process`, `ask`→`process`); `proxyteam` keeps its own enum for team routing |
| `servers.ServerStatus` | `down` · `spawning` · `up` · `retiring` (draining, takes no new work) | the orchestration catalog's `ServeStatus` (§8.4): the same four words, now for every server |
| `servers.LeaseStatus` | `leased` · `released` · `dropped` · `orphaned` | the orchestration catalog's `LeaseStatus`, unchanged |
| `pair.Level` | `tailnet` whois user equals this node's user · `cached` that check, or a tagged node, plus a device token · `always` the tailnet check plus a fresh host approval per connection | pairing plan D1 (unchanged) |
| `pair.Scope` | `view` read methods and the event stream · `answer` `view` plus answering an open approval request and replying to a question (D9) · `drive` `answer` plus `messages.send`, `dispatches.start`, `dispatches.prompt`, `dispatches.cancel` | pairing plan D6 `view`, `drive` |
| `pair.DeviceKind` | `machine` a harness on another computer (holds a machine key) · `browser` a web client (a phone or a desktop browser) | none |
| `pair.DeviceStatus` | `seen` admitted by the tailnet check alone; the record is a log entry, not an input to admission · `active` holds a live device token · `revoked` · `expired` | none |
| `pair.OfferStatus` | `open` · `redeemed` · `expired` · `revoked` | none |
| `pair.ConnStatus` | `pending` waiting for a host approval (`always`) · `admitted` · `refused` · `closed` | none |
| `proto.ApprovalKind` | `gate` a plan decision (`Gate`) · `question` a `Message` of type `question` · `conn` a pending connection or a pending pairing · `permission` a hook `ask` decision (reserved: the vendor UI renders it today) | none |
| `proto.ApprovalStatus` | `open` · `answered` · `dropped` (the subject went away) · `expired` | `GateStatus` uses the same first three words |
| `proto.Delivery` | `applied` the subject's own record changed (a gate answered, a connection admitted) · `delivered` a held session took the text as a turn · `stored` appended to the chat log, read at the session's next boundary | pairing plan `stored` |
| `proto.RPCCode` | `unauthorized` no admitted credential (401) · `forbidden` the device's scope lacks the method (403) · `unknown_method` · `bad_params` · `not_found` · `conflict` already answered, or a request id reused with other params · `busy` the held session has a turn in flight (`handleBusy`, `I/agent/live.go:538`); the text is still stored as a message · `too_old` client protocol below `min_client` · `unavailable` the store or a child could not be reached · `internal` | none. The orchestration `ErrorKind` describes how a dispatch failed and stays on the `Completion` |
| `proto.EventType` | `snapshot` · `status` · `output` · `message` · `done` · `reset` (pairing plan) · `approval` (new) | pairing plan SSE types |
| `proto.ResetReason` | `pruned` a source no longer holds the cursor's offset · `overflow` the client fell behind the stream buffer · `protocol` the cursor's version is unknown | none |
| `proto.Feature` | `rpc.v1` · `events.sse` · `dispatch.start` · `dispatch.live` · `approvals` · `inventory` · `runs` · `push.webpush` · `link.stdio` · `web` (the served page) | the `capabilities[]` strings of `GET /v1/status` (the JSON key stays `capabilities`) |
| `servers.TargetKind` | `local` · `ssh` · `rpc` | implicit in `RunOptions.Host != ""` |
| `servers.EgressPath` | `direct` · `env_proxy` the environment's `HTTP(S)_PROXY` · `ssh_socks` the host's SOCKS5 tunnel · `tailnet_exit` the host is the active exit node, so direct already leaves through it | the branches of `proxyFor` (`egress.go:105-116`) |
| `servers.AddrClass` | `public` · `literal_local` an IP literal or `localhost` written in config · `proxy_host` a host named by the proxy env · `cgnat` `100.64.0.0/10` · `resolved_local` a name that resolved into a non-public range | the branches of `guardedDial` and `rejectLocal` (`netguard.go:139-193`) |
| `servers.AdvertSource` | `runtime_file` read from a record on the same machine · `tailnet` the MagicDNS name and addresses from `tailscale status` · `offer` carried in a pairing link · `ssh_config` an ssh alias · `manual` typed by a person · `mdns` (reserved) | none |
| Reused | `Reach` and `Reason` (access T26, T27) for a peer's reachability; `DispatchStatus`, `WorkStatus`, `GateStatus`, `MessageType`, `EventType` of `wire.Event` (orchestration §1.10); `Verdict` | |

### 1.3 Server: specification and runtime record

**`servers.ServerSpec`** — what one kind of listener is. Declared in code by the package that owns the listener
(`servers.Register(spec)`, the pattern of `schemas.Register`); never a file. Replaces the constants and argv
literals listed in the table below.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `kind` | `ServerKind` | req | |
| `owner` | `string` | req | Go package that binds it |
| `links` | `[]LinkKind` | req | where it may bind, in the order it tries |
| `bind` | `string` | req | address template: `127.0.0.1:18765`, `127.0.0.1:0`, `{state}/run/mask.sock`, `{tailnet}:{port}` |
| `proto` | `Proto` | req | |
| `auth` | `[]AuthMethod` | req | every method it accepts; one is enough unless `auth_all` |
| `auth_all` | `bool` | opt | every listed method must pass (the pair listener at `cached`, `always`) |
| `lifetime` | `Lifetime` | req | |
| `started_by` | `string` | req | the verb or function that starts it |
| `record` | `string` | opt | name of the registered runtime format; empty = none |
| `singleton` | `bool` | req | one per machine and config dir |
| `secrets_in` | `[]string` | opt | credential kinds a client may send to it (names of `AuthMethod` values or `upstream`) |
| `secrets_out` | `[]string` | opt | secrets its replies can carry; empty for every listener a remote device can reach |

The rows (one per listener the harness runs or leases today, plus `pair`):

| Kind | Bind | Links | Proto | Auth accepted | Lifetime | Started by | Runtime record today | `secrets_out` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `proxy` | `127.0.0.1:18765`, else `:0` when a foreign process holds it (`serve.go:71-88`) | loopback | http+sse | `loopback_host`, then `router_secret` or `session_token` or `client_token` (`handlers.go:344`) | daemon | `proxy.Ensure` → `gateway proxy --serve` | `state/harness/proxy.json` (`router-runtime` v1) | session tokens on `/internal/session`; `LeaseReply.Password` on `/internal/opencode/lease` (router secret only) |
| `proxy-scope` | `127.0.0.1:0` (`scoped.go:37`) | loopback | http+sse | as `proxy` | process (phase, ask) or daemon (`--serve --scope`) | `server.Open`, `phase.host` | `state/harness/proxy/scopes/<team>@<id>.json` (`proxy-scope` v1) | none |
| `mask` | `{state}/run/mask.sock` | unix | http (`POST /mask`) | `file_mode` and `peer_uid` (`mask.go:142-155`) | process (the daemon's) | `proxy.StartMask` | none (the socket file) | none: replies are masked text of the same length |
| `live` | `{state}/dispatch/<DispatchID>.sock` | unix | ndjson (`LiveRequest`, then `wire.Event`) | `file_mode` and `peer_uid` (`live.go:521-525`) | process (one held dispatch; idle expiry; at most 4) | `agents dispatch --live` | none (the socket file; the dispatch record has `live`) | none |
| `opencode` | `127.0.0.1:0`, URL read from the child's stdout (`plugin.go:560-611`) | loopback | opencode | `basic_password` (`OPENCODE_SERVER_PASSWORD`) | leased (two warm slots in the daemon) or process (cold gate per run) | `Pool.spawn`, `gatedServe` | none (memory) | the child's env holds a daemon-minted `cct_` token for every Databricks profile |
| `mcp` | the child's stdin and stdout | stdio | mcp | `parent` | process (one per client) | `agents mcp` (`harness`, `msg.go:265`), `network websearch --mcp` (`websearch.go:156`) | none | none |
| `egress` | `127.0.0.1:<free>` held by `ssh -N -D` | loopback | socks5 | `none` | daemon (reused while its pid is our ssh) | `egress.Ensure` | `state/harness/ssh/egress-<sha8(host)>.json` (unregistered, no `schema`) | none |
| `oauth-callback` | `127.0.0.1` and `::1`, ports 8030–8050 (`oauth.go:300-346`) | loopback | http | `none` (the OAuth `state` parameter binds the exchange) | oneshot | `databricks login` | none | none |
| `clip` | `~/.claude/run/clip.sock`, mode 0600, opened by launchd (`ssh_bridge.go:505-519`) | unix (reached from another machine through an ssh `RemoteForward`) | ndjson | `file_mode` | on_demand | launchd agent `com.edotau.claude-code.clip` | the plist | none |
| `pair` (new) | `{tailnet}:{port}` for each tailnet address, and `127.0.0.1:{port}` | tailnet, loopback; `stdio` under `link.stdio` | http+sse | loopback: `loopback_host` and (`router_secret` or `session_token`); tailnet: per `Level` — `tailnet_whois`; plus `device_token`; plus `host_approval` | daemon | `network pair serve` | `state/harness/pair/runtime.json` (`pair-runtime`) | none; `POST /v1/pair` returns the caller's own new device token once |

Not ours, listed so the inventory is complete: `tailscaled`'s LocalAPI (we are a client, `localapi.go:59-92`); the
bind-then-close probes that pick a free port (`lanes/seed/port.go:19-30`, `driver/claude/science.go:166-174`,
`network/remote/session.go:125-136`); VS Code's own sockets watched by `I/cli/vscode/ide.go:188`. `I/dev/desktop`
and `I/cli/vscode/vscode_server.go` write config and env files and bind nothing.

**`servers.ServerRuntime`** — one running listener. Replaces `proxy.State`, `proxy.Scope`, `egress.Tunnel`,
the pairing plan's `pair-runtime`, and gives `opencode.slot` its first on-disk form (D15 decides where).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `id` | `ServerID` | req | |
| `kind` | `ServerKind` | req | |
| `machine` | `MachineID` | req | |
| `pid` | `int` | req | |
| `start` | `string` | req | process start token (`proc.StartTime`), guards pid reuse; today on `Scope.Start` only |
| `endpoints` | `[]Endpoint` | req | every address it answers on |
| `started` | `time.Time` | req | |
| `build` | `string` | opt | `textutil.BuildVersion()` |
| `exe` | `string` | opt | SHA-256 of the executable |
| `status` | `ServerStatus` | req | |
| `host` | `string` | opt | `proxyteam.Host` for a scoped proxy (`daemon`, `phase`, `detached`, `ask`); unchanged meaning |
| `team`, `scope_id` | `string` | opt | scoped proxy only (today `Scope.Team`, `Scope.ID`) |
| `level` | `pair.Level` | opt | pair listener only |
| `protocol`, `min_client` | `int` | opt | pair listener only |
| `features` | `[]proto.Feature` | opt | pair listener only |
| `egress_host` | `string` | opt | egress tunnel only (today `Tunnel.Host`) |
| `seats` | `int` | opt | opencode slot: sessions in use |
| `spec_key` | `string` | opt | opencode slot: the orchestration `ServeSpec.key` it serves |

A password, token or nonce is never a field. `ServeSlot` and `ServeSession` (orchestration §8.4) stay as they are;
`ServeSlot.tag` equals the instance part of this record's `id`.

**`servers.Lease`** — one use of a `leased` server. It is the orchestration catalog's `ServeSession` seen from the
server side; no second type is defined. Fields used here: `id`, `lease`, `trace`, `slot`, `holder {pid, start}`,
`status LeaseStatus`.

### 1.4 Endpoint and how an address is advertised

**`servers.Endpoint`** — one way to reach one server.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `link` | `LinkKind` | req | |
| `addr` | `string` | req | `loopback`, `tailnet`, `lan`: `host:port` (a MagicDNS name or an IP); `unix`: absolute path; `ssh`: the ssh destination (alias or `user@host`); `stdio`: empty; `relay`: the relay URL |
| `tls` | `bool` | opt | the listener speaks HTTPS on this address (D13) |
| `key_fp` | `string` | opt | SHA-256 of the server's public key, for a link that must pin (`lan`, `relay`) |
| `source` | `AdvertSource` | req | how the holder of this value learned it |
| `checked` | `time.Time` | opt | last successful use |

How an address reaches a client, per link:

| Link | Advertised by | Client learns it from | Trust in the address |
| --- | --- | --- | --- |
| `loopback`, `unix` | the runtime record or a path constant | `source: runtime_file` | the file is in a 0700 state dir |
| `stdio` | nothing: the parent spawns the child | — | process parentage |
| `tailnet` | Tailscale: the host's MagicDNS name and addresses | `tailscale status` (`OwnerHosts`), or the pairing link (`source: offer`) | WireGuard; `whois` on the host side. The address is not a secret |
| `ssh` | the user's ssh config | `source: ssh_config` or `manual` | ssh host keys |
| `lan` (reserved) | the pairing link, carrying `key_fp` | `source: offer` | the pinned key; discovery (`mdns`) would be untrusted |
| `relay` (reserved) | the pairing link | `source: offer` | the pinned key; the relay is untrusted |

### 1.5 Machine, device and peer

**`servers.Machine`** — this machine's identity. One file, written once.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `id` | `MachineID` | req | |
| `public_key` | `string` | req | Ed25519 public key, base64url |
| `name` | `string` | req | display name; default `os.Hostname()` at creation; editable |
| `created` | `time.Time` | req | |
| `config_id` | `string` | req | `proxy.ConfigID()` at creation; a different value on read means the config dir was copied or moved, and the file is re-minted |

What identifies a machine today and what each becomes:

| Today | Stable | Becomes |
| --- | --- | --- |
| `os.Hostname()` on `wire.Event.host`, `router/arm.go:222`, bench and memory rows | no (user-editable, not unique) | display only: `Machine.name` |
| `proxy.ConfigID()` | per directory path | `Machine.config_id` (a copy check) |
| vault `vault_id` | per vault file | unchanged, internal to the vault |
| Tailscale `Local.ID`, `NodeKey`, `DNSName`, `LoginName` | only while Tailscale is installed and signed in; `NodeKey` rotates on re-auth | `TailnetIdentity` below, recorded beside the `MachineID`, never instead of it |
| `Record.host` (the ssh host a dispatch ran on) | a name, not an identity | `ExecTarget` (§1.9) |
| pid + start token | per process | unchanged (`ServerRuntime.start`, `SessionClaims.pid/s`) |

**`pair.TailnetIdentity`** — what LocalAPI `whois` returns for one connection, reduced to what admission reads.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `node_id` | `string` | req | stable tailnet node id |
| `dns_name` | `string` | req | MagicDNS name |
| `addr` | `string` | req | the tailnet address the connection came from |
| `user_id` | `int64` | opt | empty for a tagged node |
| `login` | `string` | opt | the user's login name; display only |
| `tags` | `[]string` | opt | set for a tagged node |
| `os` | `string` | opt | `macOS`, `linux`, `iOS`, `android`, … as Tailscale reports it |
| `same_user` | `bool` | req | `user_id` equals this node's and neither side is tagged |

**`pair.DeviceRecord`** — one client as the host knows it. Persisted on the host.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `id` | `DeviceID` | req | |
| `host` | `MachineID` | req | this machine (the parent) |
| `kind` | `DeviceKind` | req | |
| `label` | `string` | req | a name a person recognises (`phone`, `work laptop`); from the offer or the client |
| `machine` | `MachineID` | opt | set when `kind` is `machine` |
| `public_key` | `string` | opt | the client's Ed25519 key when it has one |
| `tailnet` | `*TailnetIdentity` | opt | the identity seen at pairing; later connections are compared by `node_id` |
| `scope` | `Scope` | req | fixed at creation (D6) |
| `level` | `Level` | req | the level in force when it was admitted |
| `offer` | `OfferID` | opt | the offer it redeemed |
| `token_ref` | `SecretName` | opt | `PAIR_DEVICE_<DEVICEID>`; the vault holds the hash |
| `token_prefix` | `string` | opt | first 8 characters of the token, for listings |
| `created`, `last_seen` | `time.Time` | req / opt | |
| `expires` | `time.Time` | opt | token end; empty = until revoked |
| `status` | `DeviceStatus` | req | |
| `revoked_at` | `time.Time` | opt | |
| `user_agent` | `string` | opt | browser only; display |
| `push` | `*PushRef` | opt | browser only, §1.10 |

**`pair.PeerRecord`** — one host as a client knows it. Persisted on the client (the pairing plan's
`state/harness/pair/peers/<id>.json`).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `name` | `PeerName` | req | what `--peer` and overlay `host` accept |
| `machine` | `MachineID` | req | the host's identity, from `GET /v1/status` |
| `public_key` | `string` | opt | the host's key |
| `endpoints` | `[]Endpoint` | req | ordered: the first that answers is used (`rules/principles.md` → No single source) |
| `device` | `DeviceID` | opt | the id the host gave this client |
| `scope` | `Scope` | req | what the host granted |
| `level` | `Level` | req | the host's level at pairing |
| `token_ref` | `SecretName` | opt | `PAIR_PEER_<NAME>`; the vault holds the token |
| `protocol` | `int` | req | the host's protocol at last contact |
| `features` | `[]proto.Feature` | req | at last contact |
| `added`, `last_ok` | `time.Time` | req / opt | |
| `status` | `Reach` | req | `ok`, `unverified`, `unreachable`, `needs_login` (no token: pair again), `rejected` (the host answered 401: revoked) |
| `reason` | `Reason` | opt | `transport`, `http_401`, `no_credential`, `never_checked`, `expired_proof` |

### 1.6 Pairing: offer, code, token, scope, level

**`pair.Offer`** — one invitation. Persisted on the host until redeemed, expired or revoked.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `id` | `OfferID` | req | |
| `host` | `MachineID` | req | |
| `kind` | `DeviceKind` | req | which client it is for |
| `scope` | `Scope` | req | default `view` for a redeemed code (D6); `answer` for `--phone` (D9) |
| `label` | `string` | opt | becomes `DeviceRecord.label` |
| `endpoints` | `[]Endpoint` | req | what the link advertises |
| `code_hash` | `string` | req | SHA-256 of the `PairingCode` |
| `created`, `expires` | `time.Time` | req | default lifetime 5 minutes (pairing plan `--ttl 5m`) |
| `token_ttl` | `string` | opt | a Go duration for the device token; empty = until revoked |
| `status` | `OfferStatus` | req | |
| `redeemed_by` | `DeviceID` | opt | |
| `redeemed_at` | `time.Time` | opt | |

**`pair.OfferLink`** — the text a person copies or scans. Wire only; printed once, to a terminal only
(`helptext.PrintSecrets`, R14).

`<scheme>://<addr>/pair#o=<OfferID>&c=<PairingCode>` — `scheme` is `https` when the endpoint has `tls`, else
`http`. The code is in the fragment, so it is not sent in the request line, not logged by the listener and not put
in a `Referer`. A harness client reads it with `network pair connect '<link>'`; a browser loads `/pair`, and the
page posts the fragment to `POST /v1/pair`. For a reserved pinning link the fragment also carries `k=<key_fp>`.

**`proto.PairRedeem`** (request of `POST /v1/pair`) and **`proto.PairResult`**:

| Type | Field | Go type | Req | Meaning |
| --- | --- | --- | --- | --- |
| `PairRedeem` | `offer` | `OfferID` | req | |
| | `code` | `string` | req | the `PairingCode` |
| | `kind` | `DeviceKind` | req | must equal the offer's |
| | `label` | `string` | opt | |
| | `machine` | `MachineID` | opt | a harness client's identity |
| | `public_key` | `string` | opt | with `machine` |
| | `protocol` | `int` | req | the client's protocol version |
| `PairResult` | `device` | `DeviceID` | req | |
| | `token` | `string` | req for `machine` | the `DeviceToken`, returned once; a browser gets it as an `HttpOnly; SameSite=Strict` cookie instead and this field is empty |
| | `scope` | `Scope` | req | |
| | `expires` | `time.Time` | opt | |
| | `status` | `StatusDoc` | req | so the client stores `machine`, `protocol`, `features` in one round trip |

**`pair.Admission`** — the result of checking one connection. In memory; its outcome is logged.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `conn` | `ConnID` | req | |
| `link` | `LinkKind` | req | how the connection arrived |
| `level` | `Level` | req | the level applied (loopback and `ssh`/`stdio` connections record the level but are admitted by D4's rule) |
| `passed` | `[]AuthMethod` | req | the checks that passed |
| `device` | `DeviceID` | opt | |
| `scope` | `Scope` | opt | set when admitted |
| `tailnet` | `*TailnetIdentity` | opt | |
| `status` | `ConnStatus` | req | |
| `refused` | `string` | opt | which check failed, as an `AuthMethod` name |

Admission table (the pairing plan's, with the scope and the two extra links made explicit):

| Link | Level | Checks that must pass | Scope granted |
| --- | --- | --- | --- |
| `loopback` | any | `loopback_host` and (`router_secret` or `session_token`) | `drive` (D4: the same machine and user) |
| `stdio` over `ssh` | any | `sshd` and `parent` (the far `sshd` ran the command as this user) | `drive` (the same trust as overlay `host` today) |
| `tailnet` | `tailnet` | `tailnet_whois` with `same_user` | `drive` for a `machine`; for a `browser` see D10 |
| `tailnet` | `cached` | `tailnet_whois` (`same_user`, or a tagged node, D5) and `device_token` | the device record's |
| `tailnet` | `always` | `tailnet_whois` and `host_approval` for this connection | the scope the approval names |

**Why three scopes.** `drive` includes `dispatches.start`: the caller chooses the prompt, the work directory and
the route, and the agent runs with tools on (`rules/agent.md` → Tools). That is running code on the host as its
owner. A phone needs two things: to see what is waiting, and to answer it. With only `view` and `drive`, answering
from a phone means the phone holds a token that can start arbitrary work; a phone is the device most often
unlocked in other hands. `answer` grants: every `view` method, `approvals.answer`, and `messages.send` only with
`re` set to an open question's `MessageID`. It cannot name a work directory, an agent or a route, and it cannot
start a dispatch. It is not harmless: an answer becomes text an agent with tools reads. It is the smallest grant
under which the stated phone case works.

`pair.Scope.Allows(method)` is one table (the method table in §1.7 has the column). The three values are ordered:
`view` ⊂ `answer` ⊂ `drive`. Offer, list, revoke and approve are host-local verbs behind the loopback rule and are
not RPC methods; no remote scope reaches them.

### 1.7 RPC envelope, methods, version and features

**`proto.Request`** / **`proto.Response`** (`POST /v1/rpc`; over `stdio` one JSON object per line each way):

| Type | Field | Go type | Req | Meaning |
| --- | --- | --- | --- | --- |
| `Request` | `id` | `RequestID` | req | echoed; the dedup key for mutating methods |
| | `method` | `Method` | req | |
| | `params` | `json.RawMessage` | opt | the method's request type |
| | `protocol` | `int` | req | the client's protocol version |
| `Response` | `id` | `RequestID` | req | |
| | `ok` | `bool` | req | |
| | `result` | `json.RawMessage` | when `ok` | the method's result type |
| | `error` | `*RPCError` | when not `ok` | |
| | `duplicate` | `bool` | opt | this request id was already applied; `result` is the first result |
| `RPCError` | `code` | `RPCCode` | req | |
| | `message` | `string` | req | |
| | `level` | `pair.Level` | with `unauthorized` | the level in force |
| | `fix` | `string` | opt | the command that would admit or fix it (`claude-code network pair offer`) |
| | `need` | `pair.Scope` | with `forbidden` | the scope the method needs |

**`proto.StatusDoc`** (`GET /v1/status`, and the result of `status.get`):

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `protocol` | `int` | req | 1 |
| `min_client` | `int` | req | lowest client protocol served (JSON key `minClient` kept from the pairing plan) |
| `capabilities` | `[]Feature` | req | |
| `host` | `string` | req | `Machine.name` |
| `machine` | `MachineID` | req | |
| `public_key` | `string` | req | |
| `level` | `pair.Level` | req | |
| `scope` | `pair.Scope` | opt | the caller's scope when it is admitted |
| `device` | `DeviceID` | opt | the caller's device id when it has one |
| `build` | `string` | req | |
| `vapid_public_key` | `string` | opt | set with feature `push.webpush`; the browser needs it to subscribe |

Version and feature rules: additive changes only inside `/v1`; a field a reader does not know is ignored; a
missing field reads as its zero value (Orca's rule). A client whose `protocol` is below `min_client` gets
`too_old` with the build that serves it. A client checks `capabilities` before calling a method outside the base
six; a host that lacks the method answers `unknown_method`. `protocol` rises only when a field changes meaning.

**Method table.** `Scope` is the lowest scope that may call it. "Wraps" is the existing function or store.

| Method | Scope | Feature | Request type | Result type | Wraps |
| --- | --- | --- | --- | --- | --- |
| `status.get` | view | `rpc.v1` | — | `StatusDoc` | runtime record |
| `sessions.list` | view | `rpc.v1` | `{repo string opt}` | `{sessions []SessionRow}` | `<config>/sessions/<pid>.json` (`I/dev/worktree/msg.go:394-425`) |
| `agents.tree` | view | `rpc.v1` | `{files bool opt}` | `{tree tree.Doc}` | `I/agent/tree` JSON |
| `dispatches.get` | view | `rpc.v1` | `{dispatch DispatchID}` | `{dispatch DispatchView}` | `agent.Record` |
| `messages.read` | view | `rpc.v1` | `{chat ChatName, after int64 opt}` | `{messages []Message}` | `worktree.ReadMsgs` |
| `runs.list` | view | `runs` | `{plan PlanID opt}` | `{runs []RunRow}` | `state/harness/runs/*/status.json` (orchestration carrier) |
| `runs.get` | view | `runs` | `{run RunID}` | `{run Run, status RunStatus}` | the same |
| `inventory.get` | view | `inventory` | `{agent AgentID opt}` | `Inventory` (access T34) | `router.Inventory()` |
| `servers.list` | view | `rpc.v1` | — | `{servers []ServerRuntime}` | the runtime records |
| `approvals.list` | view | `approvals` | `{status ApprovalStatus opt}` | `{approvals []ApprovalRequest}` | approval log |
| `devices.self` | view | `rpc.v1` | — | `{device DeviceView}` | the caller's own `DeviceRecord` without `token_ref` |
| `push.subscribe` | view | `push.webpush` | `PushSubscription` | `{ok bool}` | the caller's own `DeviceRecord.push` |
| `push.unsubscribe` | view | `push.webpush` | — | `{ok bool}` | the same |
| `approvals.answer` for kind `gate`, `question` | answer | `approvals` | `ApprovalResponse` | `ApprovalResult` | gate answer, `PostMsg`, live turn |
| `approvals.answer` for kind `conn` | drive | `approvals` | `ApprovalResponse` | `ApprovalResult` | connection admit; the scope granted is at most the caller's own, so no device can admit another above itself |
| `messages.send` with `re` | answer | `rpc.v1` | `MessageSend` | `{message MessageID, delivery Delivery}` | `worktree.PostMsg` |
| `messages.send` without `re` | drive | `rpc.v1` | `MessageSend` | the same | `worktree.PostMsg` |
| `dispatches.start` | drive | `dispatch.start` | `DispatchStart` | `DispatchStarted` | `ask.Request` (`I/agent/ask/request.go:29-39`), background |
| `dispatches.prompt` | drive | `dispatch.live` | `{dispatch DispatchID, prompt string}` | `{delivery Delivery}` | the live socket's `LiveRequest` |
| `dispatches.cancel` | drive | `dispatch.start` | `{dispatch DispatchID}` | `{status DispatchStatus}` | `agents cancel` |
| `POST /v1/pair` (not under `/v1/rpc`) | none: the code is the credential | `rpc.v1` | `PairRedeem` | `PairResult` | offer store |

Request and result types not defined elsewhere:

| Type | Fields |
| --- | --- |
| `SessionRow` | `session session.ID` req · `pid int` req · `cwd string` req · `repo string` opt · `agent AgentID` req · `started time.Time` req · `title string` opt |
| `DispatchView` | the orchestration `Dispatch` record with these fields removed: `request.set` values (names kept), `launch` reduced to `env_names`, `capabilities`, `config_files`, and `serve.proof.nonce`. `log` stays a path; file contents are not a field |
| `DeviceView` | `DeviceRecord` without `token_ref`, `push` |
| `RunRow` | `run RunID` · `kind RunKind` · `plan PlanID` opt · `status WorkStatus` · `created time.Time` |
| `MessageSend` | `chat ChatName` req · `text string` req · `re MessageID` opt · `type MessageType` opt (default `note`; `answer` when `re` is set) · `trace *Trace` opt |
| `DispatchStart` | `request ask.Request` req (`Brief`, `Pipeline`, `Overlay`, `Prompt`, `Workdir`) · `trace *Trace` opt (the caller's run, order, stage, step, attempt, with `machine` = the caller) · `background bool` opt (default true) |
| `DispatchStarted` | `dispatch DispatchID` req · `machine MachineID` req · `events string` req (the path to follow: `/v1/events?dispatch=<id>`) · `route *route.Resolved` opt (the route the host resolved) |

Rules for `dispatches.start`: the overlay is decoded and resolved by the host with the host's registry, inventory
and vault (the rule overlay `host` follows today). The host drops `host` from a received overlay (one hop, no
re-forwarding) and refuses nothing it would run locally. The host stores `origin {device DeviceID, request
RequestID, machine MachineID}` on the dispatch record; a second call with the same `(device, request)` returns the
first `DispatchStarted` with `duplicate: true`.

### 1.8 Event stream

`GET /v1/events?dispatch=<DispatchID>&chat=<ChatName>&run=<RunID>&approvals=1` — any mix of sources; `text/event-stream`.
Each SSE record: `id: <Cursor>`, `event: <EventType>`, `data: <StreamEvent JSON>`. A comment line every 15 s keeps
the connection open. Over `stdio` the same `StreamEvent` objects are NDJSON lines.

**`proto.StreamEvent`**:

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `cursor` | `Cursor` | req | the position after this event, over every subscribed source |
| `type` | `EventType` | req | |
| `at` | `time.Time` | req | |
| `machine` | `MachineID` | req | the host |
| `data` | one of the payloads below | req | |

| Type | Payload | Source it advances | Built from |
| --- | --- | --- | --- |
| `snapshot` | `{dispatches []DispatchView, messages []Message (last 20 per chat), approvals []ApprovalRequest, runs []RunRow}` — only for subscribed sources | all, to their current end | the stores, at subscribe time and after a `reset` |
| `status` | `{trace Trace, kind NodeKind, from string, to string, why string opt}` | `d:` or `r:` | a dispatch record's status change; a run log `Transition` |
| `output` | `{dispatch DispatchID, event Event}` — the orchestration `Event` (`start`, `text`, `tool_use`, `tool_result`, `retry`, `progress`, `usage`, `error`, `takeover`, `thinking`); text fields pass the mask matcher | `d:` | `<id>.events.jsonl` through `TailEvents(ctx, rec, follow, after, w)` (`I/agent/tail.go:66`) |
| `message` | `Message` (orchestration §1.9) | `m:` | `state/harness/msgs/<chat>/log.jsonl` |
| `done` | `{trace Trace, status DispatchStatus, completion *Completion}` | `d:` | the `result` event's envelope |
| `approval` | `ApprovalRequest` (opened, or its `status` changed) | `a` | the approval log |
| `reset` | `{reason ResetReason, sources []string}` | none | the listener; a `snapshot` follows |

Resume: the client sends `Last-Event-ID: <Cursor>` (or `?since=`). The host decodes the offsets and replays each
source from its own offset, so no per-client state is kept and a listener restart loses nothing. An offset a source
no longer holds gives `reset` with `pruned` for that source. Limits carried from the pairing plan: recorded output,
not every token; persisted text is capped at 4 MiB per event and omits progress and usage
(`I/agent/wire/event.go:260-303`).

### 1.9 Remote execution as a typed target

Today two overlay strings. They stay overlay keys (R36); the resolved forms are typed.

**`servers.MachineRef`** — what a person writes: a `PeerName`, an ssh destination, a MagicDNS name, or `auto`
(first `CLAUDE_REMOTE_HOST` entry, else the single online peer answering `claude-code version`,
`I/remote/network/remote/auto.go:51`). Stored as written.

**`servers.ExecTarget`** — where a dispatch executes. Replaces `RunOptions.Host`, `Record.host`,
`route.Route.Host` as bare strings; `route.Resolved.host` (orchestration §1.3) holds the `ref`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `ref` | `MachineRef` | req | as written; empty = here |
| `kind` | `TargetKind` | req | `local` (the ref is empty or names this machine, `IsLocalHost`), `rpc` (a paired peer whose listener answers), `ssh` (the system `ssh`, today's `remoteEngine`) |
| `machine` | `MachineID` | opt | known for `local` and `rpc` |
| `peer` | `pair.PeerName` | opt | `rpc` only |
| `endpoint` | `*Endpoint` | opt | the endpoint in use |
| `tried` | `[]TargetTry` | opt | `{kind TargetKind, error string}` for each link that failed before this one |

Resolution order for a non-empty ref (ordered, runtime fallback, unless pinned): this machine → `local`; a
`PeerRecord` whose `name`, `machine` or endpoint matches and whose first endpoint answers `GET /v1/status` with
`dispatch.start` and scope `drive` → `rpc`; else `ssh`. `--peer <name>` on `agents tree|status|wait|msg|dispatch`
(pairing plan Phase 3) names a peer and resolves the same way with `ssh` left out for the read verbs, whose ssh
form is the global `--host` flag.

**`servers.EgressTarget`** — where this machine's Databricks HTTPS leaves from. Replaces overlay `remote`,
`HARNESS_EGRESS_HOST`, the `/via/<host>` path segment and `egress.WithHost` as bare strings.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `ref` | `MachineRef` | req | empty = no egress host |
| `path` | `EgressPath` | req | |
| `tunnel` | `ServerID` | opt | the `egress:<host>` tunnel for `ssh_socks` |

How the two relate to a paired peer: `ExecTarget` moves the whole run to the other machine, which then uses its own
credentials; pairing gives it a second link (`rpc`) with version negotiation, resume and request-id dedup, which
the ssh link lacks. `EgressTarget` keeps the run, config and vault here and moves only the network exit; pairing
does not change it (a SOCKS tunnel is not an RPC). They stay exclusive unless the exec target is this machine
(`ErrRemoteWithHost`).

| | overlay `host` over `ssh` (today) | overlay `host` over `rpc` (new link) | overlay `remote` |
| --- | --- | --- | --- |
| Runs where | far machine | far machine | here |
| Credentials used | far vault | far vault | this vault |
| What crosses | the overlay document and `--env` values as ssh argv (visible in `ps` on both machines); the prompt on stdin; `wire.Event` lines back | `DispatchStart` in a request body; `StreamEvent`s back | Databricks HTTPS inside a SOCKS5 tunnel |
| Version check | none | `protocol`, `min_client`, `capabilities` | none |
| Reconnect | none: a dropped ssh ends the relay | `Last-Event-ID`; the dispatch keeps running on the host | the tunnel is restarted |
| Duplicate start | possible on a retried command | refused by `(device, request)` | n/a |

### 1.10 Phone

A phone is a `DeviceRecord` of kind `browser`, scope `answer`. It talks to the same listener.

**Served page** (feature `web`): static files embedded in the binary, served by the pair listener under `/`:
`/` (the app shell), `/pair` (reads the fragment and posts it), `/app.js`, `/app.css`, `/manifest.webmanifest`,
`/sw.js`, `/icon-192.png`, `/icon-512.png`. No template is filled with state: the page gets everything through
`/v1/rpc` and `/v1/events`, so a served file never contains a credential.

**`web.Manifest`** (`/manifest.webmanifest`; the W3C Web App Manifest members used):

| Key | Type | Value |
| --- | --- | --- |
| `name`, `short_name` | string | `claude-code · <Machine.name>`, `claude-code` |
| `start_url`, `scope` | string | `/` |
| `display` | string | `standalone` (required for iOS to offer push to a Home Screen web app) |
| `icons` | list of `{src, sizes, type}` | the two PNGs |
| `theme_color`, `background_color` | string | fixed |

**`proto.PushSubscription`** (the browser's `PushSubscription.toJSON()`):

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `endpoint` | `string` | req | the push service URL for this browser; a capability URL |
| `keys.p256dh` | `string` | req | the browser's public key |
| `keys.auth` | `string` | req | the shared auth secret |
| `expiration_time` | `*int64` | opt | as the browser reports it |

**`pair.PushRef`** (on the device record): `ref SecretName` (`PAIR_PUSH_<DEVICEID>`; the vault holds the whole
subscription, since `endpoint` and `keys.auth` are secrets), `service string` (the endpoint's host, for display),
`subscribed time.Time`, `last_sent time.Time` opt, `last_status int` opt (the push service's HTTP status; 404 or
410 clears the subscription).

**`proto.Notification`** — the push payload, encrypted to the browser (RFC 8291); also the body the service worker
shows.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `v` | `int` | req | 1 |
| `kind` | `string` | req | `approval` (something waits for an answer), `done` (a dispatch or run ended) |
| `id` | `string` | req | the `ApprovalID`, or `<MachineID>/<DispatchID>` |
| `title` | `string` | req | at most 80 characters, built by Go from typed fields (`Question waiting`, `Decision D9`, `2.1 passed`); never model text |
| `path` | `string` | req | where the page opens: `/#a=<ApprovalID>` |
| `tag` | `string` | req | equals `id`; a later notification with the same tag replaces the shown one, so an item answered elsewhere is cleared by sending its closing state |
| `at` | `time.Time` | req | |

**`proto.ApprovalRequest`** — one thing waiting for a person. Appended to the host's approval log when it opens
and again when its status changes; the subject's own record stays the truth.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | |
| `seq` | `int64` | req | log position; the `a` source's offset |
| `id` | `ApprovalID` | req | |
| `kind` | `ApprovalKind` | req | |
| `machine` | `MachineID` | req | |
| `trace` | `*Trace` | opt | the run, order, stage, step, dispatch it holds up |
| `title` | `string` | req | one line, built from typed fields |
| `text` | `string` | opt | the question or decision text; masked |
| `options` | `[]Option` | opt | `{letter, text}`; a gate's options, or `approve` / `deny` for `conn` |
| `recommended` | `string` | opt | a gate's recommended letter |
| `free_text` | `bool` | req | an answer may be typed (questions: true; `conn`: false) |
| `opened` | `time.Time` | req | |
| `expires` | `time.Time` | opt | `conn` only |
| `status` | `ApprovalStatus` | req | |
| `answer` | `*ApprovalResponse` | opt | set with `answered` |
| `delivery` | `Delivery` | opt | set with `answered` |

**`proto.ApprovalResponse`** (request of `approvals.answer`) and **`proto.ApprovalResult`**:

| Type | Field | Go type | Req | Meaning |
| --- | --- | --- | --- | --- |
| `ApprovalResponse` | `id` | `ApprovalID` | req | |
| | `choice` | `string` | one of the two | an option letter, or `approve` / `deny` |
| | `text` | `string` | one of the two | a typed answer |
| | `scope` | `pair.Scope` | opt | `conn` only: the scope granted with `approve` |
| | `by` | `DeviceID` | set by the host | never taken from the request body |
| | `at` | `time.Time` | set by the host | |
| `ApprovalResult` | `status` | `ApprovalStatus` | req | `answered`, or the status it already had (`conflict`) |
| | `delivery` | `Delivery` | req | |
| | `message` | `MessageID` | opt | the `answer` message written for a question |

How each subject is opened and answered:

| Kind | Opens when | Answering does | Recorded as | Delivery |
| --- | --- | --- | --- | --- |
| `gate` | a run log `Transition` puts an order in `blocked` on an `open` `Gate` (orchestration §4) | the gate's `open` → `answered` transition, `by: person`, `answer` = the letter or text, `answered_by: owner`; the plan's `## Decisions` line is rewritten by the same `plan` verb that a local answer uses | the run log; the plan file | `applied` |
| `question` | a `Message` of type `question` is appended (a dispatch's `NEEDS_CONTEXT` hand-back produces one, orchestration §1.5) | appends a `Message` of type `answer` with `re`; and, when `trace.dispatch` holds a live socket, sends the text as one `LiveRequest` turn (D19) | the chat log | `delivered` with a live socket, else `stored` |
| `conn` | a connection arrives at level `always`, or a tagged node presents a code that needs approval | sets the connection `admitted` with the named scope, or `refused`; the answerer needs `drive` and cannot grant above its own scope | the pair audit lines | `applied` |
| `permission` | reserved | — | — | — |

An agent is never the answerer: `approvals.answer` is reachable only through an admitted device or the host's own
terminal, which matches "agents never answer a gate" (orchestration §4). A vendor's own permission prompt and
Claude Code's in-session question dialog are drawn by the vendor UI and are not reachable from here.

**What a phone, and every other remote device, never receives** (`secrets_out` is empty for the pair listener):

| Never sent | Where it could have leaked | Rule |
| --- | --- | --- |
| The router secret, any `cct_` or `cck_` token, another device's `ccd_` token | `/internal/session`, env values | those routes are not served by the pair listener; `DispatchView` has env names only |
| Any vault value; `HARNESS_VAULT_KEY`; the machine key; the VAPID key | env, overlay `set` | `request.set` values are dropped, names kept |
| An upstream credential or OAuth token | `LoginState`, `Inventory` | `Inventory` carries `Reach`, `Reason`, `fix` and names; `TokenState` has no token bytes (access T22) |
| `LeaseReply.Password`, proof nonces, a leased server's base URL | `Dispatch.serve` | `serve.proof` is reduced to its verdict; `ServerRuntime` has no password field |
| Raw environment | `Dispatch.launch` | names only (orchestration `Launch`) |
| File contents | `log` path, `config_files` | paths only; no method reads a file |
| Unmasked agent text | `output` events, `Message.text`, `ApprovalRequest.text` | every text field passes the vault matcher (`redact`) before it is written to a remote connection (D20) |
| Model text in a push title | `Notification.title` | built from typed fields only |

### 1.11 Egress rules and corporate CA as types

These describe what the code does today; nothing is added or tightened.

**`servers.EgressRule`** — one row of the egress decision (`proxyFor`, `egress.go:105-116`):

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `match` | `[]string` | req | host suffixes: `.cloud.databricks.com`, `.azuredatabricks.net`, `.gcp.databricks.com` (`workspaceSuffixes`, `egress.go:59`) |
| `when` | `string` | req | `egress_host_set` |
| `path` | `EgressPath` | req | `tailnet_exit` when the host is the active exit node or this machine (`isTailnetDirect`), else `ssh_socks` |
| `on_fail` | `string` | req | `fail` (a dead tunnel fails the request; it never falls back to direct, `docs/reference/network.md:32`) |

Every other request: `env_proxy` when the environment names one, else `direct`.

**`servers.DialRule`** — the model proxy's upstream dial rule (`guardedDial`, `rejectLocal`):

| `AddrClass` | Verdict | Evidence |
| --- | --- | --- |
| `public` | dial | `netguard.go:185-192` |
| `literal_local` | dial (the config spelled it out) | `:139-148,169-175` |
| `proxy_host` | dial | `:151-166` |
| `cgnat` | dial (tailnet MagicDNS names resolve there) | `:187` |
| `resolved_local` | refuse with the fix "spell a local gateway as a literal address in base_url" | `:187-191` |

A test binary refuses real DNS (`I/platform/nonet/nonet.go:28-33`); that is a build fact, not a rule a person sets.

**`pki.Config`** — where the corporate CA comes from. Replaces five env strings.

| Field | Go type | Req | Today |
| --- | --- | --- | --- |
| `url` | `string` | req | `PKI_URL` |
| `root_sha256` | `string` | req | `PKI_ROOT_SHA256` (the pin; `checkChain`, `pki.go:286`) |
| `root_pattern`, `issuing_pattern` | `string` (regexp) | req | `PKI_ROOT_PATTERN`, `PKI_ISSUING_PATTERN` |
| `user_agent` | `string` | opt | `PKI_USER_AGENT` |

**`pki.Site`** — one corporate site. Replaces the composed `CORP_SITES` string.

| Field | Go type | Req | Today |
| --- | --- | --- | --- |
| `name` | `string` | req | first part of `name=nameserver=nexus_url` |
| `nameserver` | `string` | req | matched against `/etc/resolv.conf` (`pickSite`, `env.go:58`) |
| `nexus` | `string` | req | package mirror URL |
| `pip_repository`, `proxy`, `no_proxy` | `string` | opt | `CORP_PIP_REPOSITORY`, `CORP_PROXY`, `CORP_NO_PROXY` (today global, not per site) |

**`pki.Bundle`** — the written CA bundle, as doctor reads it. Derived from the PEM files; not a new file.

| Field | Go type | Meaning |
| --- | --- | --- |
| `path` | `string` | `state/certs/corp-ca-bundle.pem` unless `--out` |
| `root_fp` | `string` | SHA-256 of the root; equals `Config.root_sha256` |
| `earliest_expiry` | `time.Time` | doctor fails within 30 days |
| `exports` | `[]EnvName` | `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS` when the owner left them unset |
| `trusted` | `bool` | installed in the system store (`--trust`) |

The pair listener's own TLS, when D13 turns it on, uses the certificate Tailscale issues for the node's MagicDNS
name; the corporate bundle is for outbound requests and is not involved.

## 2. Carrier table

| # | Artifact | Path pattern | Format | Why this format | Single writer | Readers | Schema key |
| --- | --- | --- | --- | --- | --- | --- | --- |
| C1 | Machine identity (`Machine`) | `state/harness/machine.json` | JSON | machine state, written once, read whole | `servers.EnsureMachine` (first pair or status verb) | every record writer that stamps `machine`; the pair listener | `machine` v1 (Record) |
| C2 | Machine key | `state/vault.db` secret `PAIR_MACHINE_KEY` | vault (bbolt) | a private key; hard rule 2 | `servers.EnsureMachine` | the pair listener and client | vault schema |
| C3 | Proxy runtime | `state/harness/proxy.json` (unchanged path) | JSON | unchanged | the daemon (`WriteState`) | launchers, doctor | `router-runtime` v1 → v2 (adds `id`, `kind`, `machine`, `endpoints`, `status`, `start`) |
| C4 | Scoped proxy runtime | `state/harness/proxy/scopes/<team>@<id>.json` (unchanged) | JSON | unchanged | the scoped proxy (`WriteScope`) | `gateway proxy --status`, doctor | `proxy-scope` v1 → v2 |
| C5 | Pair runtime | `state/harness/pair/runtime.json` | JSON | one mutable document | `network pair serve` | `network pair status`, clients on the same machine | `pair-runtime` v1 (Record) |
| C6 | Egress tunnel runtime | `state/harness/ssh/egress-<sha8(host)>.json` (unchanged path) | JSON | unchanged | `egress.Ensure` | `egress.reusable`, doctor | `egress-tunnel` v1 (new registration; today unversioned) |
| C7 | Opencode slot runtime (D15) | `state/harness/servers/opencode-<tag>.json` | JSON | today memory only, so `servers.list` cannot show it | the daemon's pool supervisor | `servers.list`, doctor | `server-runtime` v1 (Record; removed when the slot ends) |
| C8 | Offer (`Offer`) | `state/harness/pair/offers/<OfferID>.json` | JSON | one small mutable document per offer; a directory scan lists them | `network pair offer|revoke`; the listener on redeem and expiry | the listener | `pair-offer` v1 (Record) |
| C9 | Device (`DeviceRecord`) | `state/harness/pair/devices/<DeviceID>.json` | JSON | one mutable document per device; at most tens of rows, read whole at admission and cached by mtime | the pair listener (create, `last_seen`), `network pair revoke` | the listener, `network pair list` | `pair-device` v1 (Record) |
| C10 | Device token hash | vault secret `PAIR_DEVICE_<DEVICEID>` | vault | a verifier; the mechanism `clienttokens.go` already has | the pair listener | the pair listener | vault schema |
| C11 | Peer (`PeerRecord`) | `state/harness/pair/peers/<PeerName>.json` (pairing plan path) | JSON | one mutable document per host | `network pair connect|forget`; the client on each contact (`last_ok`, `status`) | `--peer`, `ExecTarget` resolution | `pair-peer` v1 (Record) |
| C12 | Peer token | vault secret `PAIR_PEER_<NAME>` | vault | a credential | `network pair connect` | the pair client | vault schema |
| C13 | Push subscription | vault secret `PAIR_PUSH_<DEVICEID>` | vault | the endpoint and `auth` are secrets | the pair listener (`push.subscribe`) | the push sender | vault schema |
| C14 | VAPID key | vault secret `PAIR_VAPID_KEY` | vault | a private key | first `push.subscribe` | the push sender | vault schema |
| C15 | Approval log (`ApprovalRequest`) | `state/harness/pair/approvals.jsonl` | JSONL | append-only history with a dense `seq`, which is the stream cursor | the pair listener | `approvals.list`, the event stream, the push sender | `pair-approvals` v1 (Log) |
| C16 | Remote call audit | the existing `state/harness/audit.jsonl` (`I/platform/audit`), one new action `pair.rpc` per mutating call and per admission result: `{device, conn, method, request, subject, result}` | JSONL | the log exists; a second file would split one history | `audit.Log` from the listener | doctor, people | the audit log's own version |
| C17 | Request dedup | field `origin {device, request, machine}` on the dispatch record; field `re` plus `from` on a message | JSON / JSONL (existing carriers) | the dedup key lives with the thing it created, so no extra index | the dispatch process; `PostMsg` | `dispatches.start`, `messages.send` | `dispatch-record` v2, `msg-log` v2 (orchestration) |
| C18 | RPC envelope, status, events | none on disk | JSON; SSE | wire | the listener and client | each other | `pair-rpc` v1, `pair-events` v1 (Wire) |
| C19 | Offer link | none on disk; a terminal line and a QR | URL | a person copies or scans it | `network pair offer` | a person | versioned by `/pair` and the `c1`-style prefixes |
| C20 | Network overlay (`pki.Config`, `[]pki.Site`, pair settings) | `state/vault.db` bucket `overlay`, key `network` | JSON document | the store `providers` and `capabilities` overlays already use; replaced by key | `configure` / `vault` verbs | `pki`, `pair` | `schema` inside the document; `network-overlay` (Store probe) |
| C21 | Served web files | embedded in the binary (`I/assets/pair/web/`) | HTML, JS, CSS, JSON manifest, PNG | what a browser loads | repo commit | browsers | the manifest has no version; the page reads `protocol` from `/v1/status` |
| C22 | Launch agent for the listener (optional) | `~/Library/LaunchAgents/<label>.plist` | plist | macOS's format; `launchd.Install` exists (`I/platform/launchd/launchd.go:47`) | `claude-code install` when the owner turns it on | launchd | none |

No sqlite store: every read is by id or a scan of a directory holding tens of files. Unchanged and reused:
`state/harness/tailscale/status.json` (30 s), `state/harness/tailscale-machines.json` (10 min),
`state/harness/remote/auto-host.json` (10 min), all three registered caches.

New rows in `I/platform/schemas`: `machine`, `pair-runtime`, `pair-offer`, `pair-device`, `pair-peer`,
`pair-approvals`, `egress-tunnel`, `server-runtime`, `network-overlay`, and the wire rows `pair-rpc`,
`pair-events`. Each new writer gets its `testdata/writers/<pkg>.txt` line (R42).

## 3. DAG

### 3.0 Node and edge types

```mermaid
flowchart TD
  Machine[Machine<br/>MachineID] -->|runs| Server[ServerRuntime<br/>ServerID]
  Spec[ServerSpec<br/>ServerKind] -->|describes| Server
  Server -->|answers on| Endpoint[Endpoint<br/>LinkKind + addr]
  Machine -->|issues| Offer[Offer<br/>OfferID]
  Offer -->|redeemed as| Device[DeviceRecord<br/>DeviceID]
  Device -->|verified by| TokenHash[(vault: PAIR_DEVICE_id)]
  Peer[PeerRecord<br/>PeerName] -->|names| Machine
  Peer -->|reaches through| Endpoint
  Peer -->|holds| Token[(vault: PAIR_PEER_name)]
  Device -->|opens| Conn[Admission<br/>ConnID]
  Conn -->|carries| Rpc[Request / Response<br/>RequestID]
  Conn -->|carries| Stream[StreamEvent<br/>Cursor]
  Rpc -->|dispatches.start| Dispatch[Dispatch<br/>MachineID/DispatchID]
  Dispatch -->|runner serve| Lease[ServeSession<br/>LeaseStatus]
  Lease -->|on| Server
  Dispatch -->|events| Stream
  Gate[Gate / question Message] -->|opens| Approval[ApprovalRequest<br/>ApprovalID]
  Approval -->|pushed as| Notif[Notification]
  Approval -->|answered by| Rpc
  Target[ExecTarget] -->|rpc| Peer
  Target -->|ssh| Ssh[system ssh]
```

| Edge | From → to | Typed as | Who creates it |
| --- | --- | --- | --- |
| runs | Machine → ServerRuntime | `ServerRuntime.machine` | the server process |
| describes | ServerSpec → ServerRuntime | `ServerRuntime.kind` | code registration |
| issues | Machine → Offer | `Offer.host` | `network pair offer` |
| redeemed as | Offer → DeviceRecord | `DeviceRecord.offer`, `Offer.redeemed_by` | the listener |
| names | PeerRecord → Machine | `PeerRecord.machine` | `network pair connect` |
| opens | DeviceRecord → Admission | `Admission.device` | the listener, per connection |
| start | Request → Dispatch | `Dispatch.origin {device, request, machine}`; `Trace.machine` on the caller's side | the host's dispatch process |
| lease | Dispatch → ServeSession | `Dispatch.serve` (orchestration §8.4) | the host's daemon |
| opens | Gate or Message → ApprovalRequest | `ApprovalID` embeds the subject id | the listener's watcher |
| answered by | ApprovalRequest → Request | `ApprovalRequest.answer.by` | the listener |
| resolves to | ExecTarget → PeerRecord or ssh | `ExecTarget.kind`, `.peer` | the launching process |

### 3.1 Pairing a second machine and driving a dispatch on it

Machines: **A** `mach-9c2e41d07ab3e655` (name `host-a`, the laptop that drives), **B** `mach-3f9a1c04b7e25d60`
(name `host-b`, the host). Both on one tailnet as the same user. B's level is `cached` so the offer path shows;
at `tailnet` steps 2–6 do not exist and the device record is created `seen` at step 8.

```mermaid
sequenceDiagram
  participant PA as person at A
  participant A as A: claude-code
  participant B as B: pair listener
  participant PB as person at B
  PB->>B: network pair serve --auth cached
  PB->>B: network pair offer --scope drive --label host-a
  B-->>PB: link (terminal only)
  PA->>A: network pair connect '<link>'
  A->>B: GET /v1/status
  B-->>A: 401 unauthorized, level cached
  A->>B: POST /v1/pair {offer, code, kind machine, machine, public_key}
  B-->>A: PairResult {device, token, scope drive, status}
  PA->>A: agents dispatch --peer host-b -- "task"
  A->>B: POST /v1/rpc dispatches.start
  B-->>A: DispatchStarted {dispatch, events}
  A->>B: GET /v1/events?dispatch=...
  B-->>A: snapshot, status, output..., done
```

| # | Where | Actor | Record written | Id | Crosses the network |
| --- | --- | --- | --- | --- | --- |
| 1 | B | `network pair serve` | `state/harness/machine.json` (first run), vault `PAIR_MACHINE_KEY`; `state/harness/pair/runtime.json` `{id: pair, kind: pair, machine: mach-3f9a…, endpoints: [{link: tailnet, addr: "host-b.example-tailnet.ts.net:7443", source: tailnet}, {link: loopback, addr: "127.0.0.1:7443"}], level: cached, protocol: 1, status: up}` | `pair` | nothing |
| 2 | B | `network pair offer --scope drive --label host-a` | `pair/offers/offer-20261204T091500.000-4c1d9e.json` `{kind: machine, scope: drive, code_hash, expires: 09:20:00Z, status: open}` | `offer-20261204T091500.000-4c1d9e` | nothing; the link is printed to B's terminal |
| 3 | — | person | — | — | the link, carried by the person (paste, or a QR read by A's camera) |
| 4 | A | `network pair connect '<link>'` | `state/harness/machine.json`, vault `PAIR_MACHINE_KEY` (first run) | `mach-9c2e…` | `GET /v1/status` → `401 {code: unauthorized, level: cached, fix: "claude-code network pair offer"}` |
| 5 | A → B | client | — | — | `POST /v1/pair` body `{offer, code: ccp_…, kind: machine, label: "host-a", machine: mach-9c2e…, public_key, protocol: 1}` inside WireGuard |
| 6 | B | listener | `whois` on the remote address → `TailnetIdentity{same_user: true}`; `pair/devices/dev-7ab3e655.json` `{kind: machine, machine: mach-9c2e…, scope: drive, level: cached, offer, token_ref: PAIR_DEVICE_DEV_7AB3E655, status: active}`; vault `PAIR_DEVICE_DEV_7AB3E655` = SHA-256 of the token; offer → `redeemed`; audit line `pair.rpc {method: pair.redeem, device: dev-7ab3e655, result: ok}` | `dev-7ab3e655` | reply `PairResult{device, token: ccd_…, scope: drive, status}` — the only time the token crosses |
| 7 | A | client | vault `PAIR_PEER_HOST_B` = the token; `pair/peers/host-b.json` `{name: host-b, machine: mach-3f9a…, endpoints: [tailnet …], device: dev-7ab3e655, scope: drive, protocol: 1, features, status: ok}` | `host-b` | nothing |
| 8 | A | `agents dispatch --peer host-b --overlay '{"agent":"codex","profile":"ws-1"}' -- "task"` | `ExecTarget{ref: host-b, kind: rpc, machine: mach-3f9a…, peer: host-b}` (in memory; printed by `--dry-run`) | — | `GET /v1/status` with `Authorization: Bearer ccd_…` → `StatusDoc{scope: drive, capabilities: [… dispatch.start …]}` |
| 9 | A → B | client | — | `r-20261204T091801.220-b7c1` | `POST /v1/rpc {id, method: dispatches.start, protocol: 1, params: {request: {Overlay: {agent: codex, profile: ws-1}, Prompt: "task", Workdir: "<path on B>"}, trace: {machine: mach-9c2e…}}}` — route names, the prompt, a path. No env value, no credential |
| 10 | B | listener, then the dispatch process | `conn-20261204T091801.100-9f3a` admitted (`passed: [tailnet_whois, device_token]`); audit line; `state/harness/dispatch/20261204T091801.240-codex.json` with `origin {device: dev-7ab3e655, request: r-…b7c1, machine: mach-9c2e…}`, `route` resolved from **B's** registry and inventory, `launch.env_names`; contract of the same id | `mach-3f9a1c04b7e25d60/20261204T091801.240-codex` | reply `DispatchStarted{dispatch, machine, events, route}` |
| 11 | B | dispatch process | `…240-codex.events.jsonl`, `.log`; B's proxy mints a `cct_` token for the child on B | | nothing |
| 12 | A ← B | client | none on A by default (`agents dispatch --peer` prints the stream; `--format json` prints the final envelope) | cursor `c1.…` | `GET /v1/events?dispatch=20261204T091801.240-codex`: `snapshot`, `status running`, `output` events (text masked), `done {status: ok, completion}` |
| 13 | A | network drops, client reconnects | — | — | the same GET with `Last-Event-ID: c1.…`; B replays from `d:…240-codex` offset 41; no event repeats |
| 14 | A | client retries step 9 after a timeout | — | same `RequestID` | B finds `origin` on the record and answers the first `DispatchStarted` with `duplicate: true`; no second dispatch |

Negative controls: a different-user or untagged-unknown node at step 4 gets `401` at every level; a `view` device
calling `dispatches.start` gets `403 {code: forbidden, need: drive}`; after `network pair revoke dev-7ab3e655` the
next call gets `401` and the open stream is closed.

### 3.2 Pairing a phone by QR and answering a question an agent is blocked on

Phone **P** on the tailnet (Tailscale app, same user). Host **B** as above, level `cached`, HTTPS on (D13 option
b), feature `push.webpush`. A dispatch on B has handed back `NEEDS_CONTEXT`.

```mermaid
sequenceDiagram
  participant PB as person
  participant B as B: pair listener
  participant P as P: browser
  participant S as push service
  participant D as dispatch on B
  PB->>B: network pair offer --phone
  B-->>PB: QR (terminal)
  P->>B: GET /pair (scanned URL)
  P->>B: POST /v1/pair {offer, code, kind browser}
  B-->>P: Set-Cookie device token, PairResult
  P->>B: push.subscribe {endpoint, keys}
  D->>B: Message type question (NEEDS_CONTEXT)
  B->>B: append ApprovalRequest open
  B->>S: encrypted Notification
  S-->>P: push
  P->>B: approvals.list / GET /v1/events?approvals=1
  P->>B: approvals.answer {id, text}
  B->>D: answer Message; LiveRequest turn if held
  B-->>P: ApprovalResult {answered, delivered|stored}
```

| # | Where | Actor | Record written | Id | Crosses the network |
| --- | --- | --- | --- | --- | --- |
| 1 | B | `network pair offer --phone --label phone` | `pair/offers/offer-20261204T100000.000-a41b07.json` `{kind: browser, scope: answer, endpoints: [{link: tailnet, addr: "host-b.example-tailnet.ts.net:7443", tls: true}], status: open}` | `offer-…a41b07` | nothing; the QR is drawn in B's terminal and encodes `https://host-b.example-tailnet.ts.net:7443/pair#o=offer-…a41b07&c=ccp_…` |
| 2 | P | camera, then browser | — | — | `GET /pair` (TLS inside WireGuard). The fragment stays in the browser |
| 3 | P → B | page script | — | — | `POST /v1/pair {offer, code, kind: browser, label: "phone", protocol: 1}` |
| 4 | B | listener | `whois` → `{same_user: true, os: iOS}`; `pair/devices/dev-51c0de9a.json` `{kind: browser, scope: answer, level: cached, user_agent, status: active}`; vault `PAIR_DEVICE_DEV_51C0DE9A`; offer → `redeemed`; audit line | `dev-51c0de9a` | reply `PairResult{device, scope: answer, status}` and `Set-Cookie: ccd=…; HttpOnly; Secure; SameSite=Strict`. The page script cannot read the token |
| 5 | P | person adds the page to the Home Screen, opens it, taps "notify me" | — | — | `GET /manifest.webmanifest`, `/sw.js`; the browser registers with its vendor's push service using B's VAPID public key (from `status.get`) |
| 6 | P → B | page | vault `PAIR_PUSH_DEV_51C0DE9A` = the subscription; `DeviceRecord.push {service: "web.push.apple.com", subscribed}`; vault `PAIR_VAPID_KEY` (first use) | | `POST /v1/rpc push.subscribe {endpoint, keys}` |
| 7 | B | dispatch `20261204T100510.300-claude` ends its turn with hand-back `NEEDS_CONTEXT` | `msgs/plan-net/log.jsonl` line `{seq: 14, type: question, from: "20261204T100510.300-claude", trace: {run: run-20261204T100000.000-3fa2c1, order: "2.1", stage: execute, step: main, dispatch: …300-claude}, text: "Which port should the listener default to?"}`; run log transition step → `stopped` (`why: NEEDS_CONTEXT`) | `plan-net#14` | nothing |
| 8 | B | listener's watcher | `pair/approvals.jsonl` line `{seq: 7, id: "question:plan-net#14", kind: question, trace, title: "Question waiting · 2.1", text (masked), free_text: true, status: open}` | `question:plan-net#14` | to open streams: `approval` event |
| 9 | B → push service → P | push sender | `DeviceRecord.push.last_sent`, `last_status: 201` | | `POST <endpoint>` with body encrypted to the browser (RFC 8291) and a VAPID header: `Notification{kind: approval, id: "question:plan-net#14", title: "Question waiting · 2.1", path: "/#a=question:plan-net#14"}`. The push service sees the endpoint, the size and the time, not the content. The question text is not in the payload |
| 10 | P → B | person taps the notification | — | | `GET /`, then `POST /v1/rpc approvals.list {status: open}` → `ApprovalRequest` with the masked text |
| 11 | P → B | person types "7443" | — | `r-…p001` | `POST /v1/rpc {method: approvals.answer, params: {id: "question:plan-net#14", text: "7443"}}` |
| 12 | B | listener | `msgs/plan-net/log.jsonl` line `{seq: 15, type: answer, re: "plan-net#14", from: "dev-51c0de9a", text: "7443"}`; `approvals.jsonl` line `{seq: 8, id, status: answered, answer: {text, by: dev-51c0de9a, at}, delivery: stored}`; audit line `pair.rpc {device: dev-51c0de9a, method: approvals.answer, subject: question:plan-net#14, result: ok}` | `plan-net#15` | reply `ApprovalResult{status: answered, delivery: stored, message: "plan-net#15"}`; `approval` and `message` events to open streams |
| 13 | B | the run's owning session, at its next boundary (the notice inbox) | run log transition step `stopped` → `running` (`why: answer plan-net#15`); a new attempt `--retry` carrying the answer | | nothing |
| 13′ | B | variant: the dispatch is a held live session | the listener writes one `LiveRequest{schema: 1, prompt: "7443"}` to `dispatch/20261204T100510.300-claude.sock`; step 12's `delivery` is `delivered` | | nothing |

The same path answers a `Gate`: step 7 is a run-log transition to `blocked` on gate `D9`; step 8's id is
`gate:<PlanID>#D9` with the gate's `options` and `recommended`; step 12 applies the gate's `open` → `answered`
transition (`answer: "b"`, `by: person`), rewrites the plan's decision line, and `delivery` is `applied`.

What P received over the whole flow: the page, its own device id and scope, the masked question, the result. It
received no token it can read, no env name, no path outside what `ApprovalRequest.trace` names.

### 3.3 A stage that runs on an opencode server leased on another machine

Run on **A**: plan `2026-12-04-schema-network`, order `3.1`, stage `review`, step `main`, with
`route: {agent: opencode, provider: databricks, profile: ws-1, model: kimi-k3, runner: serve, host: host-b}`.
The lease never leaves B: A asks B to run the step; B's own dispatch leases from B's own daemon.

```mermaid
flowchart TD
  subgraph A [machine A]
    Run[Run R / order 3.1 / stage review] --> Step[Step 1.main]
    Step --> Tgt{ExecTarget<br/>host-b}
    Tgt -->|rpc| Cli[pair client]
    Log[run log.jsonl]
  end
  subgraph B [machine B]
    Lst[pair listener] --> Inv[Inventory.Check]
    Inv --> Disp[Dispatch 2026...-opencode]
    Disp -->|LeaseOpencode, router secret, loopback| Dmn[proxy daemon]
    Dmn --> Slot[ServerRuntime opencode:lease-a1]
    Slot --> Sess[ServeSession ses_...]
    Disp -->|opencode run --server --session| Slot
    Sess -->|/p/ws-1 with cct_ token| Prx[proxy] --> Up[(Databricks)]
  end
  Cli -->|inventory.get, dispatches.start| Lst
  Disp -->|events| Lst -->|StreamEvent| Cli --> Log
```

`R` = `run-20261204T110000.000-8be21f`.

| # | Where | Actor | Record written | Id | Crosses the network |
| --- | --- | --- | --- | --- | --- |
| 1 | A | run owner decodes the order | `runs/R/run.json`; log seq 1–3 (run, order, stage → `running`) | `R/3.1/review` | nothing |
| 2 | A | route check for a stage whose target is not local | — | — | `POST /v1/rpc inventory.get {agent: opencode}` → B's `Inventory` (`RouteID`s, `Reach`, `wire`, `exposure`; no credential). A's `Inventory.Check` runs against B's rows: `opencode@databricks·ws-1/kimi-k3` is `ok`. A `Miss` fails the stage at decode with B's nearest ids, before anything runs (R8) |
| 3 | A | launcher | `ExecTarget{ref: host-b, kind: rpc, machine: mach-3f9a…}`; log seq 4 (step `1.main` → `running`) | `R/3.1/review/1.main` | nothing |
| 4 | A → B | pair client | — | `r-20261204T110002.010-77aa` | `dispatches.start {request: {Overlay: {agent: opencode, provider: databricks, profile: ws-1, model: kimi-k3, runner: serve, read_only…}, Prompt, Workdir}, trace: {plan, run: R, order: "3.1", stage: review, round: 1, step: main, attempt: 1, machine: mach-9c2e…}}` |
| 5 | B | listener → dispatch process | `dispatch/20261204T110002.300-opencode.json` `{trace: {…as sent…, dispatch: …300-opencode}, origin {device, request, machine: mach-9c2e…}, route: {agent: opencode, provider: databricks, profile: ws-1, model: kimi-k3, wire: openai, runner: serve}, status: running}` | `mach-3f9a1c04b7e25d60/20261204T110002.300-opencode` | reply `DispatchStarted{dispatch, machine, route}` |
| 6 | B | dispatch → B's daemon, loopback, router secret | `LeaseRequest{bin, dir, env, pid}` → `LeaseReply{id, base, password, proof_path, nonce, warm: true, session}` (`I/proxy/lease.go:18-34`); `state/harness/servers/opencode-lease-a1.json` `{id: "opencode:lease-a1", kind: opencode, seats: 1, status: up}` (C7); on the dispatch record `serve {id: ses_…, lease, slot: lease-a1, warm: true, holder {pid, start}, proof {verdict: pass}, status: leased}` | `opencode:lease-a1`, `ses_…` | nothing: the base URL is `127.0.0.1`, and the password and nonce stay in B's processes |
| 7 | B | `opencode run --server <base> --session <sid>`; the session's model calls go to B's proxy at `/p/ws-1/d/lease-a1/…` with the session's `cct_` token | `…300-opencode.events.jsonl` | | Databricks HTTPS from B, with B's credential |
| 8 | A ← B | stream | A: log seq 5 on `done`: `Transition{trace: {…, machine: mach-3f9a…, dispatch: …300-opencode}, kind: step, to: passed, completion: {status: ok, route, handback, findings_open: 0}, disposition: accepted}` | cursor `c1.…` | `GET /v1/events?dispatch=…300-opencode`: `status`, `output` (masked), `done {completion}` |
| 9 | B | dispatch ends | `ReleaseRequest{id}`; `serve.status: released`; slot `seats: 0` | | nothing |
| 10 | A | run owner | log seq 6–7: stage `review` → `passed` | | nothing |

If B's pair listener does not answer at step 3, `ExecTarget.kind` falls to `ssh` (`tried: [{rpc, "…"}]`) and the
step runs through today's `remoteEngine`; the record on A says which link ran. If B's lease fails at step 6 the
dispatch on B falls to its cold gated server (`gatedServe`, `pairserve.go:299-309`) and `serve.warm` is false;
A sees no difference except that field.

## 4. State machines

Actors: **host** = the pair listener process; **client** = the pair client; **person** = the human at a terminal
on the host; **device** = an admitted remote device; **daemon** = the proxy daemon; **holder** = the process that
leased; **timer** = an expiry the host checks when it next reads the record (no background sweeper is required).

**`OfferStatus`**

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `open` | person | `network pair offer` |
| `open` | `redeemed` | host | `POST /v1/pair` with the matching code before `expires`; the code is single use |
| `open` | `expired` | timer | `now ≥ expires` |
| `open` | `revoked` | person | `network pair revoke <offer>` |

Terminal: `redeemed`, `expired`, `revoked`. A wrong code changes nothing; the code is 128 bits.

**`DeviceStatus`**

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `seen` | host | first connection admitted by the tailnet check alone (level `tailnet`) |
| (new) | `active` | host | an offer is redeemed; the token hash is sealed |
| `seen` | `active` | host | the same node later redeems an offer |
| `active` | `expired` | timer | `now ≥ expires` |
| `active`, `seen` | `revoked` | person | `network pair revoke <device>`; the token hash is deleted; open streams of that device close |
| `expired`, `revoked` | (new record) | — | pairing again mints a new `DeviceID`; a record never returns to `active` |

Scope never changes on a record (D6). A `seen` record is a log entry: at level `tailnet` admission does not read it
(pairing plan: revoke at that level is removing the node or switching level).

**`ConnStatus`**

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `admitted` | host | every check the level needs passed |
| (new) | `refused` | host | a check failed; one `401` or `403` naming the level and the fix |
| (new) | `pending` | host | level `always`: an `ApprovalRequest` of kind `conn` is opened |
| `pending` | `admitted` | person or a `drive` device | `network pair approve <conn>` or `approvals.answer {choice: approve}` |
| `pending` | `refused` | person, device, or timer | `deny`, or the request expired |
| `admitted` | `closed` | client, host | the stream ended, the device was revoked, or the listener stopped |

**`ServerStatus`** (the orchestration catalog's four words, for every server)

| From | To | Who | When |
| --- | --- | --- | --- |
| `down` | `spawning` | the starter (`Ensure`, `Pool.supervise`, `network pair serve`) | a start is asked for |
| `spawning` | `up` | the server | it holds its address and wrote its runtime record |
| `spawning` | `down` | the starter | it failed to bind or prove itself; backoff for the opencode slots (2 s doubling to 60 s) |
| `up` | `retiring` | the server | a stop, a replacement by a newer build, or idle retirement; the proxy drains up to 2 minutes |
| `retiring` | `down` | the server | drained; the record is removed |
| `up` | `down` | the reaper or a health check | the pid is gone, or two health checks failed |

**`LeaseStatus`** (unchanged from the orchestration catalog; restated with actors)

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `leased` | daemon | a seat was free, the session was created, its env set, its proof passed |
| `leased` | `released` | holder | the run ended; `ReleaseRequest{id}` |
| `leased` | `dropped` | holder or daemon | `ReleaseRequest{drop: true}`, a failed run, a canceled context, or the session was deleted |
| `leased` | `orphaned` | daemon | the holder's pid and start token no longer match (polled every 2 s) |

A lease never crosses machines, so no remote actor appears in this table.

**`ApprovalStatus`**

| From | To | Who | When |
| --- | --- | --- | --- |
| (new) | `open` | host | the subject opened: a gate blocks an order, a `question` message arrived, a connection is `pending` |
| `open` | `answered` | a device with scope `answer` or higher (`drive` for kind `conn`), or the person at the host | `approvals.answer`, or the local verb that answers the subject (the watcher sees the subject change and closes the request, so a local answer and a remote one cannot both win: the second gets `conflict`) |
| `open` | `dropped` | host | the subject went away: the gate was dropped, the run was canceled, the question's dispatch ended |
| `open` | `expired` | timer | `conn` only |

An agent never makes any of these transitions. `answered` is terminal; a gate reopened by a person opens a new
log line with the same `ApprovalID` and status `open`.

**Peer `Reach`** (the access catalog's enum, applied to a `PeerRecord`): `unverified` (just added, or `last_ok`
older than the trust window) → `ok` (a call answered) → `unreachable` (transport failure; not a verdict on the
token) → `ok`; `ok` → `rejected` (the host answered `401`: revoked) → `needs_login` after the stored token is
removed; `needs_login` → `ok` only by pairing again. Written by the client on each contact.

## 5. Transport options, grounded in this repo

Effort: S = one package, under about 300 lines; M = two or three packages or a new protocol surface; L = a new
subsystem. Licences are as listed in Appendix A5 of the parent plan plus what this session's searches showed; module
facts not re-read this session are marked "A5".

### 5.1 The eight pairing designs

| # | Design | Reuses from the code | New Go dependency (module, licence) | Cannot do | Effort |
| --- | --- | --- | --- | --- | --- |
| 1 | Tailscale via the installed daemon: bind tailnet addresses, `whois` per connection | `localAPI` with macOS app port and unix socket discovery (`localapi.go:59-112`); `CachedStatus`, `OwnerHosts`, `IsLocalHost`, `ResolveHost` (`host.go`); `tailnetNets` (`ops.go:261`); the client-token hash mechanism (`clienttokens.go`); `launchd.Install` | none (`net/http` SSE) | reach a device that is not on the tailnet; work where Tailscale is not allowed; identify a tagged node's user | S for the listener and `whois`; M with the client verbs and levels (the pairing plan's Phases 1–5) |
| 2 | `tsnet` embedded node | the vault for the node's auth key (`SaveAuthKey`, `ops.go:166`); `MintKey` | `tailscale.com/tsnet` (BSD-3, A5) — a large module tree (wireguard-go, gVisor netstack) | reuse the machine's existing node identity: each harness instance becomes its own tailnet node with its own name, key expiry and ACL entry; it needs an auth key minted through the admin API (`tailscale --token` needs the owner's terminal, `docs/reference/network.md:12`) | M; the binary grows by tens of MB (not measured here) |
| 3 | SSH with the harness on both ends, RPC over stdio | `remoteEngine` and `--stdin-framed` (`I/agent/remote.go`); `StreamArgs`, ControlMaster reuse, `Bin()`, `PathPrefix` (`network/remote/ssh.go`); the global `--host` flag; `auto` host resolution; `mcpstdio`'s line loop as the framing model | none (the system `ssh`, as today; `golang.org/x/crypto/ssh` is not needed) | serve a phone or any browser; push events when no ssh process is running; work without an ssh server on the host | S: `network pair stdio` speaks the §1.7 envelope and §1.8 events as NDJSON |
| 4 | mTLS with a pairing code that pins a certificate | `Machine.public_key` (D8 makes the key exist); the offer and device records; `crypto/tls`, `crypto/x509`, `crypto/ed25519` | none | find the host's address by itself (the link must carry it); cross NAT; give a phone browser a trusted certificate (a self-signed pin is not a secure context without a manual trust step) | M |
| 5 | Noise or PAKE with mDNS on the LAN | the offer's short code | `github.com/grandcat/zeroconf` (MIT, A5) and `github.com/schollz/pake` (MIT, A5), or `golang.org/x/crypto` for Noise primitives | leave the LAN; work on networks that block multicast (many corporate and guest networks); serve a browser | M |
| 6 | Outbound WebSocket to a relay both sides dial | the §1.7 envelope unchanged; the device token | `github.com/coder/websocket` (already indirect, `go.mod:25`; ISC per its repository — check before promoting) **and a relay service to run** | run without a third machine we operate and secure; keep traffic private without app-layer encryption (the relay sees it otherwise) | L |
| 7 | WebRTC data channel | nothing | `github.com/pion/webrtc/v4` (MIT, A5); a signalling service; usually TURN | connect without signalling; avoid a relay on symmetric NAT | L |
| 8 | libp2p | nothing | `github.com/libp2p/go-libp2p` (MIT, A5) — a large tree | serve a browser without extra transports; stay small | L |

### 5.2 The four phone designs

| | Design | Reuses | New Go dependency | Cannot do | Effort |
| --- | --- | --- | --- | --- | --- |
| a | A web page served over the tailnet | the pair listener; `whois` (the phone's Tailscale app makes it a same-user node); `embed` for the files | none | reach a phone without the Tailscale app or off the tailnet; show anything while the page is closed | S on top of design 1 |
| b | A QR carrying a one-time code | `Offer`, `PairingCode`; `helptext.PrintSecrets` for terminal-only output | a QR encoder for the terminal: `github.com/skip2/go-qrcode` (MIT, A5) or `rsc.io/qr` (BSD-3) | add reach: it only removes typing; the phone still needs a link to the host | S |
| c | Push with a link back | `Notification`, the approval log, the vault for the subscription and VAPID key | Web Push: `github.com/SherClockHolmes/webpush-go` (MIT, A5), or about 200 lines over `crypto/ecdh`, `crypto/hkdf`, `crypto/aes` and `crypto/ecdsa`. ntfy: none (one HTTPS POST through `httpx`) | Web Push: work without HTTPS (a service worker needs a secure context); on iOS, work unless the page was added to the Home Screen on iOS 16.4 or later, with `display: standalone` in the manifest (searched this session). ntfy: keep the title private from the ntfy server unless the owner self-hosts it; it needs the ntfy app | S (ntfy), M (Web Push with the service worker) |
| d | Passkey approval | the device record (a credential id and public key would be two more fields) | `github.com/go-webauthn/webauthn` (BSD-3, A5) | work without HTTPS; work unless the relying-party id is a registrable domain suffix of the page's host (searched this session). Whether a tailnet's `<name>.ts.net` counts as registrable depends on `ts.net`'s Public Suffix List entry — **unverified** | M |

Facts gathered this session for the "unconfirmed" list in A5: Tailscale Serve adds `Tailscale-User-Login`,
`Tailscale-User-Name` and `Tailscale-User-Profile-Pic` to proxied requests, strips them from incoming ones, and
does not fill them for tagged nodes; Serve and `tailscale cert` both need HTTPS certificates enabled for the
tailnet, and the certificate is a Let's Encrypt certificate for the node's `ts.net` name. Not checked: the LocalAPI
path that returns that certificate to a local program (Tailscale's own Go client has a call for it); Taildrop;
libp2p hole punching.

### 5.3 Recommendation

| Role | Choice | Why |
| --- | --- | --- |
| Default | Design 1: the installed Tailscale, tailnet bind, `whois` (the pairing plan's D7, unchanged) | no new dependency; the identity, encryption and NAT traversal are Tailscale's; every helper it needs but `whois` exists |
| Fallback where Tailscale is not allowed | Design 3: the same RPC envelope and event objects over `ssh` stdio (`link.stdio`) | no new dependency and no new listener; ssh is the one cross-machine path the harness already has and the one most managed networks allow; it turns today's overlay `host` path into a versioned protocol |
| Phone | a + b, with c as Web Push when HTTPS is on: a served page, a QR that carries the one-time code, scope `answer` | one listener and one protocol for every client; the page works at level `tailnet` with no pairing at all, and the QR adds the token for `cached`; Web Push keeps notification content away from the push service, which ntfy's public server does not |
| Leave room, do not build | `lan` + `pinned_key` (design 4), `relay` (design 6), `mdns` advertisement (design 5), passkey proof on an approval (design d), ntfy as a second notifier | each is one enum value and at most two optional fields already in this catalog (`LinkKind`, `AuthMethod`, `AdvertSource`, `Endpoint.key_fp`); none needs a schema bump to add |
| Not planned | tsnet, WebRTC, libp2p | each adds a large dependency or a service and reaches no case design 1 plus design 3 leave out, except the one below |

The one stated case only a relay reaches: a phone that is neither on the tailnet nor on the host's LAN (for example
on a cellular network, with Tailscale not permitted on the phone or on the host). Designs 1–5 cannot reach it;
designs 6 and 7 can, through a third machine. The owner's requirements name a phone and name Tailscale; they do not
name that case, so a relay stays out of scope. With Tailscale allowed on both ends the phone on cellular is already
reached by design 1 (Tailscale's own relays carry it).

## 6. Human-authored documents

What a person writes in this area is small. Three candidates were weighed:

| Document | Who writes it | Options | Choice and why |
| --- | --- | --- | --- |
| Network overlay: PKI source, corporate sites, pair listener settings | the owner, rarely | (a) a JSON document in the vault's `overlay` bucket under key `network`, edited through `configure` and `vault` verbs; (b) a `network.yaml` in the config dir; (c) keep env strings | (a). The provider and capability overlays already live there with replace-by-key and one loader; `PAIR_AUTH` (D3) and the PKI names are vault env today, so the settings stay in one store; the document can reference secrets by name beside them. YAML's comments are its one advantage and this document has about a dozen keys. (c) is what "typed over composed" rules out: `CORP_SITES` is three values joined by `=` and `,` |
| Peer list | nobody: `network pair connect` writes `PeerRecord` | (a) machine state JSON per peer; (b) a hand-written YAML peer list | (a). A peer's `machine`, `device`, `scope` and token reference come from the host's reply; a hand-written row could not supply them. The only fields a person chooses are the name and, on a network with no tailnet, an endpoint — both are arguments of `connect` |
| A stage's target machine | the plan or order author | (a) the `route:` block of a task in the plan's per-task YAML, or of an order in `*.order.yaml` (orchestration §5.1, §5.2), with the existing key `host`; (b) a new document | (a). It is one key in a document that already exists and is already YAML for the reasons the orchestration catalog gives (authored, commented, strict decode) |

No Markdown document is proposed. Nothing here is prose that a model or a person reads for meaning; the Markdown
this area touches is the existing `docs/reference/network.md` and `skills/tailscale/SKILL.md`, which change in the
commit that changes the behaviour they describe.

**Network overlay** (`overlay` bucket, key `network`; strict decode, unknown key = error naming the nearest):

| Key | Type | Req | Meaning | Replaces |
| --- | --- | --- | --- | --- |
| `schema` | int | req | 1 | — |
| `pki.url` | string | opt | page listing the CA certificates | `PKI_URL` |
| `pki.root_sha256` | string | with `pki.url` | the root's pin | `PKI_ROOT_SHA256` |
| `pki.root_pattern`, `pki.issuing_pattern` | string (regexp) | with `pki.url` | link patterns | `PKI_ROOT_PATTERN`, `PKI_ISSUING_PATTERN` |
| `pki.user_agent` | string | opt | | `PKI_USER_AGENT` |
| `sites[]` | list of `{name, nameserver, nexus, pip_repository, proxy, no_proxy}` | opt | corporate sites, first match by nameserver | `CORP_SITES`, `CORP_PIP_REPOSITORY`, `CORP_PROXY`, `CORP_NO_PROXY` |
| `pair.port` | int | opt | listener port; default chosen at implementation | `network pair serve --port` default |
| `pair.links` | list of `LinkKind` | opt | default `[tailnet, loopback]` | — |
| `pair.https` | bool | opt | serve TLS with the tailnet certificate (D13) | — |
| `pair.offer_ttl`, `pair.token_ttl` | duration string | opt | defaults `5m`, empty | `--ttl` default |
| `pair.push` | `none` or `webpush` | opt | default `none` (D14) | — |
| `pair.name` | string | opt | overrides `Machine.name` in status and the page title | — |

The level is not in this document: it stays vault env `PAIR_AUTH` with `--auth` overriding (D3). The env names in
the "Replaces" column keep working for one release and win when set, the rule `network pki` already applies to
owner-set CA variables.

Example (as `claude-code vault get overlay network` would print it):

```json
{
  "schema": 1,
  "pki": {"url": "https://pki.example.internal/certs", "root_sha256": "<64 hex>",
          "root_pattern": "root.*\\.crt", "issuing_pattern": "issuing.*\\.crt"},
  "sites": [{"name": "site-a", "nameserver": "10.0.0.2", "nexus": "https://nexus.example.internal"}],
  "pair": {"port": 7443, "https": true, "push": "webpush", "offer_ttl": "5m"}
}
```

**Stage target** (inside a plan task block or an order file; no new key):

```yaml
# the block under the task line "- [ ] 3.1 — Review the listener on the build machine"
owns: [internal/remote/network/pair/server.go]
route: {agent: opencode, provider: databricks, profile: ws-1, runner: serve, host: host-b}
```

## 7. Old → new mapping, then open decisions

### 7.1 The pairing plan's names

| Pairing plan | Here | Change |
| --- | --- | --- |
| `GET /v1/status` `{protocol, minClient, capabilities[], host, level}` | `proto.StatusDoc` | adds `machine`, `public_key`, `scope`, `device`, `build`; same keys otherwise |
| `capabilities[]` strings | `[]proto.Feature` | named values; the JSON key is unchanged |
| `POST /v1/rpc` `{id, method, params}` → `{id, ok, result\|error}` | `proto.Request`, `proto.Response`, `proto.RPCError` | adds `protocol` on the request, `duplicate` on the response, a typed `code` |
| methods `sessions.list`, `agents.tree`, `dispatches.get`, `messages.read`, `messages.send`, `dispatches.start` | the same six | typed request and result structs; twelve more methods behind features |
| `GET /v1/events` types `snapshot`, `status`, `output`, `message`, `done`, `reset` | `proto.EventType` | adds `approval` |
| "cursor = source+offset", `Last-Event-ID` | `proto.Cursor` | one value holding every subscribed source's offset |
| `POST /v1/pair` redeems a code | `proto.PairRedeem` → `proto.PairResult` | typed; a browser gets a cookie |
| level `tailnet`, `cached`, `always`; `PAIR_AUTH`, `--auth` | `pair.Level` | unchanged |
| scope `view`, `drive` | `pair.Scope` | adds `answer` between them (D9) |
| "device token (hash sealed in the vault)" | `DeviceToken` `ccd_…`, vault `PAIR_DEVICE_<DEVICEID>` | its own prefix and vault names, so the model proxy never accepts it |
| "single-use 128-bit code" | `PairingCode` `ccp_…` in `Offer.code_hash` | unchanged size |
| `state/harness/pair/runtime.json` (`pair-runtime`) | `ServerRuntime` at the same path | the shared runtime shape |
| `state/harness/pair/peers/<id>.json` (`pair-peer`) | `PeerRecord` at `peers/<PeerName>.json` | the id is the peer name |
| (no host-side device file named) | `DeviceRecord` at `pair/devices/<DeviceID>.json` | new |
| `network pair serve\|status\|connect\|offer\|list\|revoke\|approve` | the same verbs | `offer --phone`, `offer --scope`, `connect '<link>'`, `stdio` (the ssh link), `forget <peer>` |
| `--peer <name>` on `agents tree\|status\|wait\|msg\|dispatch` | `pair.PeerName` → `ExecTarget{kind: rpc}` | overlay `host` resolves to the same thing (D11) |
| "client request id stored in the record for dedup" | `proto.RequestID`; `Dispatch.origin` | typed |
| "returns `stored`, not `delivered`" | `proto.Delivery` | adds `delivered` (live turn) and `applied` |
| `network pair approve <pending-id>` | `ConnID`; `ApprovalRequest` of kind `conn` | the same approval can come from a `drive` device |
| later options: QR with pinned key, SPAKE2 short code, Ed25519 device keys, `--lan`, `--relay` | `LinkKind lan`, `relay`; `AuthMethod pinned_key`; `Endpoint.key_fp`; `Machine.public_key` | room left, not built; the Ed25519 machine key is the one piece proposed now (D8) |

### 7.2 Today's listeners and network names

| Today | New |
| --- | --- |
| `proxy.State{schema, pid, port, started, exe}` in `proxy.json` | `ServerRuntime{kind: proxy}`; `port` becomes `endpoints[0].addr` (the old key is read for one version) |
| `proxy.Scope{schema, team, id, pid, start, port, build, started, exe, host}` | `ServerRuntime{kind: proxy-scope, team, scope_id, host}` |
| `proxyteam.Host` `daemon`, `phase`, `detached`, `ask` | unchanged on `Team` and `ServerRuntime.host` |
| `proxyteam.Lifetime` `shared`, `phase`, `standing`, `ask` | unchanged on `Team`; `ServerSpec.lifetime` uses `daemon`, `process` |
| `proxy.Listener{PID, Exe, Started, ConfigDir, Installed, Current}` (`listeners.go:25`) | unchanged: it describes any process holding the port, ours or not |
| `proxy.Status` | unchanged (a CLI payload); gains nothing |
| `egress.Tunnel{host, port, pid}` | `ServerRuntime{kind: egress, egress_host}` at the same path, registered |
| `opencode.slot`, `serveProc` (memory) | `ServeSlot` (orchestration) plus `ServerRuntime{kind: opencode}` |
| `proxy.LeaseRequest`, `LeaseReply`, `ReleaseRequest` | unchanged, loopback only; listed in `ServerSpec.secrets_out` for the `proxy` row |
| `wire.LiveRequest{schema, prompt}`, `LiveSocket(id)` | unchanged; described by `ServerSpec{kind: live}`; reachable remotely only through `dispatches.prompt` |
| `mcpstdio.Server{Name, Version, Tools}` | unchanged; described by `ServerSpec{kind: mcp}` |
| mask socket constants (`redact.SocketPath`, `MaskPath`) | unchanged; `ServerSpec{kind: mask}` |
| `com.edotau.claude-code.clip` launchd socket | unchanged; `ServerSpec{kind: clip}` |
| OAuth callback ports 8030–8050 | unchanged; `ServerSpec{kind: oauth-callback}` |
| overlay `host`, `RunOptions.Host`, `Record.host`, `route.Route.Host` | `MachineRef` in, `ExecTarget` out |
| overlay `remote`, `HARNESS_EGRESS_HOST`, `/via/<host>`, `egress.WithHost` | `MachineRef` in, `EgressTarget` out |
| `CLAUDE_REMOTE_HOST`, `auto`, `auto-host.json` | unchanged inputs to `MachineRef` resolution |
| `tailscale.Local`, `peer`, `Machine` | unchanged; `TailnetIdentity` is the new per-connection view |
| `wire.Event.host` (`os.Hostname()`) | kept as display; `StreamEvent.machine` is the identity |
| `ConfigID()` in `X-Claude-Code-Proxy-Config` | unchanged header; also `Machine.config_id` |
| `MintClientToken` / `RevokeClientToken` (`cck_`, `HARNESS_PROXY_CLIENT_<NAME>`) | unchanged for editors; the hash-and-seal pair is shared by `ccd_` tokens under `PAIR_DEVICE_…` |
| access T24 `ProxyTokenKind` `router_secret`, `session`, `client` | adds `device` |
| `PKI_*`, `CORP_*` env strings | `pki.Config`, `[]pki.Site` in the network overlay |
| `guardedDial` / `rejectLocal` branches | `DialRule` rows (documentation of the same code) |
| `proxyFor` branches | `EgressRule`, `EgressPath` |

### 7.3 Decisions

- [ ] D8 — What identifies a machine
  a) a random id in `state/harness/machine.json` · b) an Ed25519 key pair: the id is a hash of the public key, the
  private key is sealed in the vault · c) the Tailscale node id
  Today: nothing persisted; `os.Hostname()` on events; `ConfigID()` names a directory path.
  Facts: (c) exists only while Tailscale is signed in, and `NodeKey` rotates on re-auth (`cli.go:82`). (a) costs
  one file. (b) costs one file, one vault secret and one key generation, and is what `lan` and `relay` links would
  pin later, so adding them needs no identity migration.
  Recommended: b · Blocks: every record that stamps `machine`; `Trace.machine` (D16)
  Answer: —
- [ ] D9 — A third scope for phones
  a) keep `view` and `drive` only · b) add `answer`: `view` plus `approvals.answer` and replies to an open question
  Today: D6 defines two scopes. `drive` includes `dispatches.start`, which runs an agent with tools on in a
  directory the caller names.
  Facts: with (a) a phone that answers must hold a token that can start work. With (b) the token can only reply to
  something already waiting; an answer is still text an agent reads.
  Recommended: b · Blocks: the phone flow (§3.2); `offer --phone`
  Answer: —
- [ ] D10 — Scope of a same-user phone at level `tailnet`
  a) `drive`, as D6 says for same-user peers · b) a client of kind `browser` gets `answer` at level `tailnet`; it
  gets `drive` only by redeeming a `drive` offer
  Today: D6: "same-user `tailnet` peers get `drive`". A phone with the Tailscale app is a same-user peer, so its
  browser would get `drive` with no pairing step.
  Facts: (b) narrows D6's answer for one client kind and is the owner's call (R40: it is admission at a socket,
  D2, but it grants less than D6 does). The served page offers no "start a dispatch" control under either option;
  the difference is what a script on that phone could call.
  Recommended: b · Blocks: the admission table (§1.6)
  Answer: —
- [ ] D11 — How a run names another machine
  a) overlay `host` keeps its meaning and resolves through ordered links: `rpc` when the name is a paired peer
  whose listener answers, else `ssh` · b) a new overlay key `peer` beside `host`
  Today: `host` = ssh only; `--peer` is planned for five `agents` verbs.
  Facts: (a) adds no key and gives existing `host` users version checks, resume and dedup when a peer is paired;
  the link that ran is on the record (`ExecTarget.kind`, `tried`). (b) adds a key and a cross-key rule
  (`peer` with `host`, `peer` with `remote`).
  Recommended: a · Blocks: §1.9; the `route` block of plans and orders
  Answer: —
- [ ] D12 — Fallback where Tailscale is not allowed
  a) the same protocol over `ssh` stdio (`network pair stdio`) · b) `lan` with a pinned key (mTLS) · c) none:
  overlay `host` over ssh stays as it is
  Today: (c). 0 new dependencies for (a); (b) needs a reachable address and gives a browser no trusted certificate.
  Recommended: a; keep the enum values for (b) · Blocks: `link.stdio`
  Answer: —
- [ ] D13 — HTTPS on the tailnet address
  a) HTTP only: the page works while open; no service worker, no push, no install to the Home Screen · b) opt-in
  HTTPS using the certificate Tailscale issues for the node's `ts.net` name (`pair.https`)
  Today: no listener. Facts: (b) needs HTTPS certificates enabled for the tailnet (an admin-console setting) and the
  certificate is issued by a public CA, so the node's `ts.net` name appears in public certificate-transparency
  logs. D7's choice stands under both: the listener binds the tailnet address itself and still calls `whois`.
  Recommended: b, off by default · Blocks: D14; the cookie's `Secure` attribute
  Answer: —
- [ ] D14 — Notifications to a phone
  a) none · b) Web Push (payload encrypted to the browser; one new dependency or about 200 lines of stdlib; a VAPID
  key in the vault; iOS needs 16.4 and the page on the Home Screen) · c) ntfy (no dependency; the ntfy server reads
  the title unless self-hosted; needs the ntfy app)
  Today: none. Recommended: b when D13 is b, with the title built from typed fields only; else a · Blocks:
  `push.*` methods, `Notification`
  Answer: —
- [ ] D15 — Where runtime records live
  a) `proxy.json`, the scope files and the egress files keep their paths and adopt the `ServerRuntime` shape; new
  kinds write under `state/harness/pair/` and `state/harness/servers/` · b) every listener's record moves to
  `state/harness/servers/<ServerID>.json`
  Today: 2 registered formats, 1 unregistered, 4 listeners with no record. Facts: (b) changes every reader of
  `proxy.json` (launchers, doctor, the status line, `postInternal`).
  Recommended: a · Blocks: schema bumps `router-runtime`, `proxy-scope`
  Answer: —
- [ ] D16 — `Trace.machine`
  a) add an optional `machine MachineID` to the orchestration catalog's `Trace` (empty = this machine) · b) keep
  `Trace` local and carry `<MachineID>/<DispatchID>` in a separate field on each record that needs it
  Today: `Trace` has no machine; `DispatchID` is unique on one machine only.
  Recommended: a — one field, in the struct every record already embeds · Blocks: §3.3
  Answer: —
- [ ] D17 — Home of the network settings
  a) vault overlay key `network` (JSON) · b) a `network.yaml` file · c) keep `PKI_*` and `CORP_*` env strings
  Today: (c), 9 env names, one of them a composed list. Recommended: a · Blocks: §6
  Answer: —
- [ ] D18 — New direct dependencies
  a) a QR encoder (`github.com/skip2/go-qrcode`, MIT, or `rsc.io/qr`, BSD-3) · b) Web Push
  (`github.com/SherClockHolmes/webpush-go`, MIT) or stdlib · c) neither: print the link only, no push
  Today: neither is in `go.mod`. `github.com/coder/websocket` is not needed (SSE). Facts: `go.mod` is Go 1.27.4 and
  `crypto/hkdf` is already imported (`I/platform/vault/key.go:7`), so every primitive Web Push needs (`crypto/ecdh`,
  `crypto/hkdf`, `crypto/aes`, `crypto/ecdsa`) is in the standard library; RFC 8291 prints a worked example to
  check the encryption against. The library adds two transitive modules (a JWT package and `x/crypto`).
  Recommended: a now; for b, the standard library, and only with D14 option b · Blocks: `offer --phone`
  Answer: —
- [ ] D19 — Delivering an answer to a waiting dispatch
  a) store the `answer` message only; the owning session picks it up at its next boundary (today's delivery) ·
  b) also send it as a turn when the dispatch holds a live socket · c) also start the `--retry` attempt from the
  listener
  Today: (a) for every message. Facts: (b) uses the existing `LiveRequest`; a busy session answers `busy` and the
  message is still stored. (c) makes the listener a second owner of a run's status.
  Recommended: b · Blocks: `Delivery`
  Answer: —
- [ ] D20 — Masking text sent to remote devices
  a) every text field written to a remote connection passes the vault matcher · b) send text as recorded
  Today: transcripts are masked by `secrets-out` and `doctor secrets`; dispatch event logs are stored as produced.
  Facts: (a) costs one matcher pass per event (the mask socket's work); it changes what a remote reader sees, not
  what any agent may do.
  Recommended: a · Blocks: §1.10's last table
  Answer: —

## Phases

No runnable surface: this document is a schema design. Phase 0 (baseline capture) and the implementation phases are
written after approval stop 1. The gate every later commit would run:

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/platform/servers/... ./internal/remote/...
```

## Risks

- **Risk: `whois` behind a subnet router or exit node** (pairing plan). Catcher: admit only when `whois` returns a
  node and the remote address is inside `tailnetNets`; negative control from a non-tailnet source.
- **Risk: a cookie-held token and cross-site requests.** Catcher: `SameSite=Strict`, and `/v1/rpc` requires a
  custom request header, as the model proxy does with `X-Claude-Code-Proxy`; live check from another origin.
- **Risk: `answer` read as harmless.** It is text an agent with tools reads. Catcher: the audit line names the
  device for every answer; scope is shown in `network pair list`.
- **Risk: the LocalAPI certificate call.** Not read in this repo and not checked this session. Catcher: read
  Tailscale's Go client before D13 option b is built; fall back to the `tailscale cert` command.
- **Risk: `ts.net` and passkeys.** Unverified; it affects only the reserved design d.
- **Risk: the cursor grows with subscribed sources.** A stream following 30 dispatches carries about 1.5 KB per
  event id. Catcher: measure at implementation; the page subscribes to approvals and one dispatch at a time.
- **Risk: two answers to one approval.** Catcher: `conflict` on the second; control: answer the same gate locally
  and remotely in one live check.
- **Risk: reading this schema as isolation** (as the orchestration catalog says of its own). `ServerSpec.secrets_out`
  records what a listener can emit; it confines nothing. Catcher: `servers.list` and a doctor row print it.
- **Unverified.** `tree.Doc`'s exact shape and the session file's fields (named from the pairing plan's evidence);
  WSL behaviour of `whois`; the licence of `github.com/coder/websocket`; binary growth from `tsnet`.

## Tasks

None until approval stop 1.

## Differences from the Argon draft

The other model's draft is job `20261204T081359.148-gemini` (model `databricks-gemini-4-argon`, status `done` after
12m35s; about 950 lines, read from `claude-code agents result`). It was read in full for sections 1–2 and by
section headings, recommendations and worked examples for sections 3–6; its code claims were spot-checked against
`16d159845`.

Folded in from it:

- **VAPID public key in the status document.** The browser cannot subscribe without it. Added
  `StatusDoc.vapid_public_key`.
- **A busy held session is its own answer.** Its `conflict_busy` code maps to `live.go`'s `handleBusy`. Added
  `RPCCode busy`.
- **A notification replacement tag.** Its `CollapseTag` clears a notification once the item is answered on another
  device. Added `Notification.tag`.
- **Approving a connection is not an `answer`-scope act.** The draft has a separate `approve` scope. This catalog
  had `approvals.answer` at scope `answer` for every kind, which let a phone admit a new device at a higher scope
  than its own. Fixed by rule instead of a fourth scope: kind `conn` needs `drive`, and the granted scope is at
  most the caller's.
- **Web Push from the standard library.** It names the primitives; `crypto/hkdf` is already imported here. D18 now
  recommends the standard library for that part.
- **Four MCP protocol versions** are accepted (`mcpstdio.go:83`), not one. The `mcp` row says so.

Disagreements:

| Topic | Argon draft | This document | Reasoning |
| --- | --- | --- | --- |
| Machine id | `HostID` `hst_<hostname or tailnet slug>` | `MachineID` from a key fingerprint (D8) | a hostname is editable and not unique; a tailnet slug exists only with Tailscale. The draft's own `lan` fallback needs a key to pin and has none |
| Dispatch id format | `^\d{8}-\d{6}-[0-9a-f]{8}$`, "from `envelope.go`" | `<stamp>-<agent>`, unchanged | the code and this job's own id (`20261204T081359.148-gemini`) show the second form |
| Id style | `srv_`, `ep_`, `dev_`, `peer_`, `ofr_`, `con_`, `req_`, `sub_`, `ntf_`, `apr_`, `qst_`, `ans_`, `tun_`, `egr_` — 14 new id types | 8 new id types; endpoints, tunnels, rules, subscriptions and notifications have no id of their own | an endpoint is a value on its server or peer; a tunnel is a `ServerRuntime`; a subscription is one per device. An id nothing refers to is a field to keep in step |
| Pairing code | 60 bits (`cco_XXXX-XXXX-XXXX`), with an RPC code `rate_limited` for failed attempts | 128 bits (`ccp_` + 32 hex), no attempt counter | the pairing plan already says "single-use 128-bit code". A 60-bit code needs a failed-attempt limit, which is a new threshold (R40); a 128-bit code in a QR or pasted link needs none |
| Scopes | a set per device from four: `view`, `answer`, `approve`, `drive` | one of three ordered values | D6 fixes one scope per device at pairing. `approve` is covered by the rule above. Its worked example gives a phone all four and starts a dispatch from it, which is the case `answer` exists to avoid |
| Level `tailnet` and tagged nodes | a node with `tag:claude-pair` is admitted automatically | a tagged node is admitted only at `cached` or `always` after redeeming a code | pairing plan D5, answered by the owner |
| Level `cached` | a tailnet node id **or** a device token | the tailnet check **and** a device token | pairing plan D1's table |
| Questions | new records `DecisionQuestion`, `DecisionAnswer` with `QuestionID`, `AnswerID`, stored under `pair/questions/`; `ApprovalRequest` only for connections and scope elevation | one `ApprovalRequest` over three existing subjects: `Gate`, a `question` `Message`, a pending connection | the orchestration catalog already defines `Gate`, `MessageType question` and `answer` with `re`; a second question store would hold the same fact twice. The draft does not say how a `Gate` is answered |
| Where questions come from | "an agent calling `ask_question`", a plan-review stop, an idle live session | a `NEEDS_CONTEXT` hand-back's `question` message, an open `Gate` | `git grep ask_question -- internal` is empty; a vendor's in-session question dialog is drawn by the vendor UI and has no hook here |
| An idle live session as a "question" | `live_turn`, answerable at scope `answer` | `dispatches.prompt`, scope `drive` | sending an arbitrary next prompt to a tools-on session is driving it |
| Scope elevation | an `ApprovalKind scope_elevation` raises a paired device to `drive` | not offered | D6: scope is chosen at pairing and never widened |
| Status words | `ApprovalStatus` `pending, approved, denied, expired, canceled`; `QuestionStatus` `pending, answered, expired, canceled`; `ServerStatus` `starting, serving, draining, stopped, failed`; `LeaseStatus` with seven values | `open, answered, dropped, expired`; the orchestration catalog's `down, spawning, up, retiring` and `leased, released, dropped, orphaned` | one vocabulary per kind of thing: `GateStatus` already says `open, answered, dropped`, and the two server enums already exist in a sibling catalog |
| Stream cursor | one cursor per source (`dsp:<id>:<seq>`), several in `?after=` | one value holding every subscribed source's offset | a browser's `EventSource` resends a single `Last-Event-ID` on reconnect; with per-source ids only the last event's source would resume |
| Stream log | a new `pair/events.jsonl` holding question, approval and server events | `approvals.jsonl` only; dispatch, chat and run events are replayed from their own logs | the pairing plan's "no new event database" |
| Server status event | `server.status` on the stream | `servers.list` only | no stated reader for it; left out, cheap to add |
| Envelope | `schema`, `sent_at`, `replied_at`, `device_id` in the request | `protocol` on the request; the device comes from the connection | a device id in the body is either ignored or trusted; the listener already knows the caller |
| Version negotiation | date strings and a hello/welcome exchange | integer `protocol`, `min_client`, `capabilities` on `GET /v1/status` | the pairing plan's status contract, already settled |
| Listener inventory | 8 kinds; the mask socket "per session" | 10 kinds plus the bind-then-close probes | the egress SOCKS tunnel, the OAuth callback and the clip bridge are listeners too; the mask socket is one per daemon (`StartMask` in `Serve`, `serve.go:48`) |
| Runtime records | all moved to `state/harness/servers/<id>.json`, with symlinks at the old paths | existing paths kept (D15) | every reader of `proxy.json` would change; a symlink is a second thing to keep right |
| Opencode lease on disk | `opencode/leases/<id>.json` including `base_url`; a `PluginProof` record with `expected_nonce` | no lease file: `Dispatch.serve` (orchestration) records it; no nonce in any record | the nonce is what proves the plugin loaded; writing the expected value beside the proof path defeats the check |
| Running on a leased server elsewhere | exec mode `opencode_remote` "over loopback or tailnet"; overlay key `server_lease` | the far machine runs the dispatch and leases locally (§3.3); no new overlay key | `LeaseReply` carries a loopback URL and the server password; reaching it from another machine means sending both. A new overlay key is not needed |
| Peer cache | `peers.json` replacing `tailscale/status.json`, `tailscale-machines.json` and `auto-host.json` | the three caches stay | they have different lifetimes (30 s, 10 min, 10 min) and different writers; a `PeerRecord` is a pairing result, not a cache of the tailnet |
| Fallback without Tailscale | LAN TLS with a pinned client certificate for devices, ssh for workstations | ssh; `lan` reserved | a phone browser does not treat a self-signed host as a secure context without a manual trust step, so the page could not register a service worker; a client certificate on a phone is a profile install |
| Phone designs compared | PWA with Web Push, ntfy, a native app, a chat-bot bridge | A5's four: served page, QR token, push, passkey | the brief names A5's list; the draft does not weigh the passkey option |
| Human-authored documents | a Markdown note per peer in the memory bank with `admission` and `default_scopes` in frontmatter; "launch overlay stored with `vault set overlay <name>`" | no Markdown; a `network` document in the vault overlay; `host` in a plan's or order's `route:` | settings in a memory note are either not read by code (then they are not settings) or make the memory bank configuration. The level is `PAIR_AUTH` (D3) |
| `tsnet` cost | "+18–25 MB", "~80 packages" | "tens of MB (not measured here)" | no measurement in either document; stated as unmeasured |
| Package paths | `internal/config/vault`; `tailscale.Machine` in `api.go` | `internal/platform/vault`; `cli.go:441` | checked with `git grep` |

Not taken, with no disagreement on substance: a persisted `Notification` log with `acknowledged` and
`superseded` statuses (this catalog keeps `last_sent` and `last_status` on the device and the audit line); the
device id embedded in the token (`ccd_<dev>_<secret>`), which saves a scan over tens of hashes.
