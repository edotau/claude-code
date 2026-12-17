# Reusable harness installation request

Copy the request below into an agent session on the target machine. Replace the bracketed selections, or leave
them for discovery when the machine already has an established setup.

```text
Set up or repair claude-code on this machine and connect [T3 / another named host / generic MCP client].
Use the existing checkout at [path, or discover it]; if absent, use github.com/edotau/claude-code.
Keep the machine's existing branch, uncommitted work, unrelated host settings and credentials intact.

Read the repository instructions, setup memory, and skills/harness-setup/SKILL.md first. Discover the OS,
architecture, config root, binary directory and installed agent tools. Use the shared bootstrap/install/sync
implementation and the host adapter plan; do not build a parallel configuration path for one agent.

Generate a machine-specific claude-code bootstrap plan, apply the authorized local setup, and connect the host
through its supported API or configuration interface. In T3 use its MCP tools, not live settings.json edits.
Preserve vendor-specific capabilities and native management commands. Report any host action that cannot be
automated rather than claiming it was applied. Do not change organization budgets or machine security policy.

Verify agent-setup and context-store health, idempotent sync, canonical launch paths, and a fresh MCP handshake
and harmless tool call. Distinguish configuration checks from actual model/tool execution. Install committed
changes when the proxy is idle; do not push unless requested. Finish with exact results and remaining steps.
```

For a machine without a checkout, download and inspect `bootstrap.sh` from the chosen repository revision, then run:

```sh
bash bootstrap.sh --host t3
```

Use `--host mcp` for a generic MCP host. The shell installer installs the core and prints the host connection plan;
it does not configure the external host by itself. Existing installations can obtain that plan directly:

```sh
claude-code bootstrap --host t3 --format json
claude-code doctor agent-setup ctxstore --all
```

The [bootstrap reference](../reference/bootstrap.md) defines supported adapters and paths. The
[setup reference](../reference/setup.md) describes the canonical agent entrypoints and current T3 provider choices.
