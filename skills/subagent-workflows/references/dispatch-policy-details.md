# Dispatch policy details

## Overlay

One route request type, `route.Overlay` (`internal/core/route`), is filled from `agents dispatch` and
`gateway resolve` flags and from a plan task's `route:` block. Keys:

| Key | Values | Meaning |
| --- | --- | --- |
| `agent` | `claude`, `codex`, `copilot`, `gemini`, `opencode` | The vendor CLI; never `pi` |
| `provider`, `profile` | registry names | Endpoint platform and account; they travel together |
| `model` | plain id | No route prefix; never substituted |
| `runner` | `cli`, `pi`, `serve`, `sdk`, `http`, `auto` | How the agent is run |
| `tier` | `fast`, `standard`, `deep`, `frontier` | Selects tier rotation instead of the pin |
| `effort` | `minimal`, `low`, `medium`, `high`, `xhigh` | Reasoning effort |
| `pool` | `auto`, `claude`, `native`, `hybrid`, `databricks` | The model slots the planner considers |
| `fallback` | `none`, `pin`, `agents`, `all` | Which hops follow the lead ([cost-routing.md](cost-routing.md)) |
| `direct` | bool | The route goes straight to the vendor, not through a gateway |
| `env` | name to value | Non-secret values or vault references only, never credential bytes |

A plan task's `agent:` and `tier:` fill the same keys (`internal/flow/plan`). The brief never carries the route.

## Code mode and abilities

Vendor features that every agent implements differently go through one entry point: an ability, bound per dispatch
by `Bind` in `internal/driver/registry`.

| Ability | What it does | Harness implementation |
| --- | --- | --- |
| `fan_out` | One agent runs several workers at once | A workflow `kind: fan_out` step; fits any runner |
| `code_mode` | The agent writes scripts that call its tools | The harness code-mode extension; needs runner `pi` |
| `code_only` | Every tool call goes through scripts | The same extension; needs runner `pi` |

- `--ability fan_out` (or `=harness`) binds the harness implementation. It is the default because each worker then
  has its own record, route, budget and reviewer; a native fan-out is one dispatch to the harness.
- `=native` binds the dispatch agent's own feature through its switch (`env`, `settings_env`, `config_key`, `rpc`,
  `tool` or `extension`). `=<agent>` binds that agent's feature and resolves a route for it.
- A native row binds only after its live check passed (`verified`), on a runner it lists, and, when it is
  direct-only, on a direct route. Otherwise the binding is `applied: false` with a reason naming who could serve it
  (for example `copilot native fan_out is unverified; can run it here: harness`). Nothing is substituted and the
  dispatch runs without that ability; the record's `abilities` keeps the decision.
- `claude-code agents abilities` shows which rows are verified on this machine.
