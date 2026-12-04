# Dispatch policy details

A dispatch bills the selected profile. Delegate when another route costs less
or offers a different perspective; the main session integrates and verifies.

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
| `fallback` | [Fallback modes](#fallback) | Which hops follow the lead |
| `direct` | bool | The route goes straight to the vendor, not through a gateway |
| `env` | name to value | Non-secret values or vault references only, never credential bytes |

A plan task's `agent:` and `tier:` fill the same keys (`internal/flow/plan`). The brief never carries the route.

Use the machine's pins unless the task calls for an override. Read the profile
from caller input or the resolved route; never hardcode it. Preview one task:

```bash
claude-code gateway resolve <agent> --task "<representative task>"
```

The preview shows the lead and fallback hops in order, why each was selected,
and why others were skipped (mode, model, availability or health). See
[model precedence](agent-runtime.md#model-precedence) for pin and tier selection
and [drivers](agent-runtime.md#drivers) for supported runners.

## Fallback

| Mode | Candidates after the lead |
| --- | --- |
| `none` (default) | No others. If the lead cannot start, the run fails with the reason. |
| `pin` | The agent's pin and its recorded fallbacks. |
| `agents` | Also other agents' pins and candidates in the same pool and tier. |
| `all` | Every reachable candidate, ending on `claude`. |

`gateway resolve --fallback <mode>` previews these choices. `agents dispatch`
has no fallback flag and uses the default. A planned fallback is not necessarily
tried: [supervision](agent-runtime.md#supervision) defines when to advance.

## Verify and compare

- Report the recorded `route` and, when the agent supplies it, `reported_model`.
  See [records](agent-runtime.md#records) for the outcome of each hop tried.
- When a leaf was asked to delegate, use `claude-code agents tree` to confirm
  that a child dispatch exists under it.
- Tally runs by agent and status with `claude-code agents status --format json`.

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
