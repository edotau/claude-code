# Host bootstrap plans

`claude-code bootstrap` produces a read-only handoff for connecting an installed harness to an external host.
It reuses the install package's projection planner and launcher checks. Core installation remains in
[`bootstrap.sh`](../../bootstrap.sh), `make install` and `claude-code agents sync`; this command performs no
installation, authentication, host registration or model calls.

```bash
claude-code bootstrap --host t3
claude-code bootstrap --host t3 --format json
claude-code bootstrap --host mcp --dry-run
```

`t3` is the default adapter. `mcp` emits a generic stdio handoff without assuming a vendor settings schema or
provider launcher support. `--dry-run` makes the default explicit; there is no `--apply`. An unknown host or
unsupported platform returns an error. Missing prerequisites appear in a successful report so a fresh machine
can still obtain its setup plan; exit 0 means the plan was produced, not that installation is complete.

## Machine paths

Run the command on the machine that will execute the MCP server and provider CLIs. macOS and Linux on amd64 or
arm64 are supported. Windows setup runs inside WSL; a Windows host's transport into WSL remains a host action.

- Home comes from the current process's home directory.
- Config comes from `--config-dir`, then the shared `CLAUDE_CONFIG_DIR` resolver, normally `$HOME/.claude`.
- Source comes from `--root`, defaulting to config. It does not silently select the current worktree.
- Binaries come from `--bin-dir`, then an executable `claude-code` in config/bin, source/bin or `$HOME/.local/bin`,
  in that order. On a fresh machine the expected location is config/bin.
- Agent directories use the existing `CODEX_HOME`, `COPILOT_HOME`, `GEMINI_CLI_HOME`, `OPENCODE_CONFIG_DIR`,
  `XDG_CONFIG_HOME` and `PI_CODING_AGENT_DIR` resolvers. `GEMINI_CLI_HOME` is the home containing `.gemini`.

All path overrides must be absolute. Overrides retain their configured locations, including symlinks; the shared
config resolver may resolve the default config path. Missing paths are reported without creating them. The canonical
MCP environment contains these machine paths and a PATH with the canonical binary directory first, preserving
the remaining search directories. It does not copy other environment variables, credentials or vault contents.
This changes the MCP child's environment only; the host's provider processes still need the correct CLI PATH.
Relative entries and known per-session Claude/Codex helper directories are excluded from the saved PATH so a
shared MCP process does not retain one agent session's command wrappers.

```bash
CLAUDE_CONFIG_DIR="$HOME/harness" claude-code bootstrap --host t3 \
  --root "$HOME/harness" --config-dir "$HOME/harness" --bin-dir "$HOME/harness/bin" --format json
```

The host MCP spec supports custom paths. Some existing local sync operations have narrower layout support:
host launchers are generated only under `$HOME/.claude/bin`, and `agents sync` reads the installed config checkout.
The plan reports this limitation. If `--config-dir` differs from the current process's config, local projection
inspection is skipped; rerun with matching `CLAUDE_CONFIG_DIR` to inspect the shared sync plan. Do not select an
absent or foreign launcher just because its recommended path appears in the report.

## T3 registration

The `mcp` object uses the shared `vendorcfg.MCPServer` model:

```text
name: harness
transport: stdio
command: <resolved bin directory>/claude-code
args: [agents, codemode, --mcp]
env: <resolved home and config directories>
```

1. Inspect the intended T3 environment/project and its existing `harness` server entry.
2. Use `t3_mcp_server_update` with `name` from `mcp.name` and a `server` containing `command`, `args`, `env` and
   `enabled: true`. Choose the intended scope explicitly. The API does not need the canonical `transport` field.
   Preserve unrelated servers and any required existing secret references; never paste secret values into the plan.
3. Inspect provider instances in T3's UI. Set each intended binary path to a healthy `provider_entrypoints` entry,
   keeping the instance's login, model, arguments and routing choices. The planner assumes no provider-settings API.
4. Reconnect MCP or start a fresh session. Verify `initialize`, `tools/list` and one read-only harness tool.

`claude-code configure t3 --apply` does steps 2 and 3 through T3's server ([setup](setup.md)). Never edit T3's
`settings.json` to apply this plan. Repeated registration should leave an already matching entry
alone. The planner does not inspect T3's private settings or certify the selection of a particular instance.

Native launchers preserve each protocol: Codex `app-server`, OpenCode `serve`, Claude CLI flags and Pi runner RPC.
`codex-unified` is an optional combined native/Databricks entry point; routed launchers are listed only when present.
A locally healthy file is a candidate, not evidence that the host supports or has selected that protocol.

## Verification and separate phases

The report separates these responsibilities:

| Phase | Existing mechanism | Evidence |
| --- | --- | --- |
| Core installation | `bootstrap.sh` or `make install` | Source, settings, binary and shell prerequisites |
| Local projection | `agents sync --dry-run`, then reviewed `agents sync` | Shared generated-file plan; retains foreign settings through existing merge rules |
| Local verification | `doctor agent-setup`, `doctor ctxstore`, `doctor hooks mods` | File/PATH reachability, context database, hooks and mods |
| External host | Supported MCP API or documented UI | Correct environment/project and provider-instance selections |
| Running session | Reconnect or start fresh, then inspect MCP catalog | New process sees current configuration |

JSON commands carry separate argv and environment fields. Text commands use shell quoting for paths with spaces
or apostrophes. None is executed by the planner. Local projection observations cover the shared harness sync
planner; the separate doctor commands cover hooks and deeper conformance. Running sessions retain the environment
they launched with, and file checks cannot establish fresh tool connectivity or paid model inference.

## Adding a host

Add one declarative entry to `install.HostAdapters()` in
[`internal/ops/install/hostplan.go`](../../internal/ops/install/hostplan.go). Declare the documented registration
method and whether provider-path recommendations apply. Add the ID to `bootstrap.sh`'s supported host list so the
shell installer can reject unknown adapters before changing the machine. The generic machinery supplies machine
discovery, the canonical MCP model, local sync observations and verification steps. Add adapter tests; do not introduce runtime
plugin loading, a second installer, a new credential store or a guessed vendor configuration schema.

See [setup](setup.md) for the full install chain and vendor-specific capabilities.
