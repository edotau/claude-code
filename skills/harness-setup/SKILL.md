---
name: harness-setup
description: Bootstrap or repair the claude-code harness on a machine and connect an external host such as T3. Use when setting up, repairing, or auditing agent CLI installations.
metadata:
  scope: global
  paths:
    - bootstrap.sh
    - internal/ops/install/**
    - docs/reference/setup.md
---

# Harness setup

Use the existing installer and host adapters to make this machine's configured agents share the harness.
The shared contract is the configuration data and lifecycle; vendor-specific transports and declared abilities
remain distinct. Read [setup](../../docs/reference/setup.md) and [host bootstrap](../../docs/reference/bootstrap.md)
for the selected surface. A copyable request is in [the installation prompt](../../docs/templates/harness-install.md).
Resolve this skill's symlink before following repository-relative links; a projected `~/.agents/skills` path is not
the checkout root. An installed `bootstrap --format json` plan also names the checkout in `machine.root`.

Once the harness tools are available, batch independent reads and checks through `run_goroutines` or `ctx_batch`.
Keep dependent installation steps sequential. Use direct commands for simple actions; use Python only when its
structured processing is useful, not as a faster shell or a replacement for the Go scheduler.

1. Establish the machine, OS/architecture, shell, checkout/config/bin roots, installed agents and requested host.
   Read the repository instructions and relevant setup memory. Inspect existing configuration before writing it;
   use canonical path resolvers instead of copying another machine's absolute paths or credentials.
2. With no checkout, use the repository's `bootstrap.sh`, optionally `--host t3` or `--host mcp`. On an existing
   checkout, preserve its branch and edits, then use the documented toolchain, install and `agents sync` path.
   Installation uses committed HEAD. Respect an active proxy or dispatch queue when replacing the running build.
3. Generate `claude-code bootstrap --host <host> --format json`. This is a read-only plan, not proof that the host
   was configured. Inspect prerequisites, local projections, the MCP spec, provider entrypoints and external actions.
   Apply local repairs through the shared installer/sync commands that the plan names.
4. In T3, use `t3_mcp_servers_read` and `t3_mcp_server_update` to register the plan's canonical harness MCP server.
   Preserve unrelated servers and stored secrets. Where no provider-settings API exists, follow the explicit T3
   UI steps in setup.md; do not modify live `~/.t3/userdata/settings.json`. For another host, use its supported
   configuration mechanism with the generic MCP plan. An unknown adapter needs a declared mapping, not guessed keys.
5. Run `claude-code doctor agent-setup ctxstore --all` and inspect the planned sync again for idempotence. Open a
   fresh MCP connection, compare its `serverInfo.version` build suffix with `claude-code version`, list its tools,
   and perform a harmless tool call. Existing sessions can retain an older process or tool catalog after install.
6. Report the installed revision, configured agents/host, concrete checks, any intentional capability differences,
   and external steps that remain. Do not equate configuration, a compiled binary, route resolution, inference or
   model quality; each needs its own observation. Keep unsupported layouts explicit rather than marking them done.

Secrets belong in the vault or the provider's credential flow. Host setup does not imply changing organization
budgets, access controls, or another machine's configuration. When those block verification, finish independent
work and name the exact prerequisite. Never add a new restriction hook to enforce setup.
