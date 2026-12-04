# Access control

The tailnet policy file (HuJSON, admin console **Access Controls**) denies everything by default. Write new rules as
grants (SKILL.md, Gotchas); read ACLs only to understand and convert existing policies. Editing the policy is the
owner's action: propose the change, do not apply it.

For the full conversion table or an unfamiliar capability schema fetch
<https://tailscale.com/docs/reference/grants-vs-acls>; for a grant that misbehaves,
<https://tailscale.com/docs/reference/troubleshooting/grants>.

## ACL to grant

```json
// ACL (legacy)
"acls": [{ "action": "accept", "src": ["group:engineering"], "dst": ["tag:server:*"] }]

// Grant
"grants": [{ "src": ["group:engineering"], "dst": ["tag:server"], "ip": ["*"] }]
```

A grant has no `"action"` (it always accepts) and moves the port list out of `dst` into `"ip"`: `["*"]` is every
port, `["tcp:22", "tcp:443"]` restricts.

## Policy file sections

Top-level keys: `groups`, `tagOwners`, `grants`, `acls`, `ssh`, `autoApprovers`, `nodeAttrs`, `postures`. A new
tailnet starts allow-all (every member reaches every device, SSH as non-root); tighten it for production.

```json
"groups": { "group:engineering": ["alice@example.com", "bob@example.com"] },
"tagOwners": { "tag:server": ["group:ops"], "tag:ci": ["group:engineering"] }
```

Tags give a server, CI runner or IoT device an identity of its own: the tag owns the device, not a person. Apply
a tag with an auth key at registration or in the admin console. Tagged devices have key expiry off by default.

### Grants with application capabilities

```json
"grants": [{
  "src": ["group:engineering"],
  "dst": ["tag:nas"],
  "app": { "tailscale.com/cap/drive": [{ "shares": ["docs", "media"] }] }
}]
```

SSH is not a grant capability; it has its own top-level `"ssh"` section.

### SSH rules

```json
"ssh": [
  { "action": "check", "src": ["group:ops"], "dst": ["tag:prod"], "users": ["root"], "checkPeriod": "8h" },
  { "action": "accept", "src": ["autogroup:member"], "dst": ["autogroup:self"], "users": ["autogroup:nonroot"] }
]
```

Actions: `accept`; `check` (the user signs in again with the identity provider, default `checkPeriod` 12 hours); `deny`.

### Auto-approvers

```json
"autoApprovers": { "routes": { "10.0.0.0/8": ["tag:infra"] }, "exitNode": ["tag:exit"] }
```

## Sources, destinations and autogroups

Use users (`alice@example.com`), groups (`group:engineering`), tags (`tag:server`), IPs and CIDRs. Autogroups:
`autogroup:member` (all users), `autogroup:self` (the user's own devices), `autogroup:internet` (exit node traffic),
`autogroup:nonroot` (any SSH user except root).

## Least privilege and just-in-time access

Give narrow standing access through tags and groups, then layer time-limited elevation on top:

- **Accessbot**: request and approve access in Slack; it expires on its own.
- **Device posture attributes**: key-value facts that a grant can require (`srcPosture`).
- **SSH check mode** (`"action": "check"`, `checkPeriod`): forces a fresh sign-in for risky sessions.

Fetch before writing any of these:

- Replace standing admin access with on-demand elevation:
  <https://tailscale.com/docs/features/access-control/just-in-time-access>
- Add an approval step such as Slack: <https://tailscale.com/docs/features/tailscale-accessbot-jit>
- Least-privilege production access for an audit:
  <https://tailscale.com/docs/use-cases/infrastructure-access/manage-least-priviledged-and-jit-access>
