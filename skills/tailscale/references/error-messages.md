# Error and status messages

Tailscale documents each client message (app, `tailscale`, `tailscaled`) and each admin console message on its own
page. Match the quoted text or health warning to a row below (for a paraphrase, match the symptom: "something about a
relay server" points at the DERP rows), fetch the page, and report its cause and fix. No match: fetch the hub
<https://tailscale.com/docs/reference/messages>. Broader problems: [connectivity.md](connectivity.md).

## Client messages

Each page is `https://tailscale.com/docs/reference/messages/client/<suffix>`.

| The user sees | Suffix |
| --- | --- |
| "Coordination server reports an issue" | `coordination-server-issue` |
| "Could not apply configuration" | `could-not-apply-config` |
| Docker connectivity broken by stateful filtering | `docker-stateful-filtering` |
| "Invalid packet filter" | `invalid-packet-filter` |
| Local log misconfiguration | `local-log-config-error` |
| "MagicSock function not running" | `magicsock-receive-func-error` |
| "Network map response timeout" | `network-map-response-timeout` |
| "Network down" or a network status warning | `network-status` |
| Relay server unavailable (no DERP connection) | `no-derp-connection` |
| No home relay server | `no-derp-home` |
| "Out of sync" (not in map poll) | `not-in-map-poll` |
| Linux DNS: `resolv.conf` overwritten | `resolv-conf-overwritten` |
| Blocked by Screen Time | `screen-time-controlclient` |
| "Security update available" | `security-update-available` |
| Windows network configuration failed | `set-network-category-failed` |
| Tailscale SSH unavailable with SELinux | `ssh-unavailable-selinux-enabled` |
| "Encrypted connection failed" (TLS) | `tls-connection-failed` |
| "Update available" | `update-available` |
| "Using an unstable version" | `using-unstable-version` |

## Console messages

Each page is `https://tailscale.com/docs/reference/messages/console/<suffix>`.

| The user sees | Suffix |
| --- | --- |
| "Your account is not an administrator" | `account-not-admin` |
| SSO authentication failed while retrieving identity provider details | `auth-failed-sso` |
| Login name change detected | `login-name-change` |
| Multiple users with the same login | `multi-user-login` |
| "You don't have access to the admin console" | `no-access` |
| "Error 500: no auth service" | `no-auth-service` |
| The organization restricts joining external tailnets | `org-has-restrictions` |
| "Reached use limit" | `reached-use-limit` |
| "Failed to load sharing information" | `sharing-failure` |
