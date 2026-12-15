# Choosing and dispatching an agent

A dispatch bills the selected profile. Pick the cheapest sufficient route or another model family for a second
perspective; the main session integrates and verifies.

## Choose an agent

Choose a [role](../SKILL.md#leaf-types) for the brief, then choose the agent that runs it:

| Agent | Typical work |
| --- | --- |
| `claude` (default) | Authoring and in-repo edits |
| `codex` | Delegated edits, plan vetting and review |
| `copilot` | Mechanical edits and repairs |
| `gemini` | Research and wide codebase sweeps |
| `opencode` | Code and documentation |

For review, choose a model family other than the author's. For runner support, see [Drivers](agent-runtime.md#drivers).

## Overlay

One route request type, `route.Overlay` (`internal/core/route`), is filled from `agents dispatch` and `gateway resolve`
flags and from a plan task's `route:` block. Keys:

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

A plan task's `agent:` and `tier:` fill the same keys (`internal/dispatch/plan`). The brief never carries the route.
Use the machine's pins unless the task calls for an override; read the profile from caller input or the resolved route,
never hardcode it. Preview one task with `claude-code gateway resolve <agent> --task "<representative task>"`. When the
Databricks arm, pool, or models are requested, pass `--pool databricks` so dispatches lock to Databricks
`/serving-endpoints` models (never AI Gateway or first-party pins) and verify with
`claude-code gateway resolve <agent> --pool databricks`. See [model precedence](agent-runtime.md#model-precedence) for
pin and tier selection.

## Fallback

| Mode | Candidates after the lead |
| --- | --- |
| `none` (default) | No others. If the lead cannot start, the run fails with the reason. |
| `pin` | The agent's pin and its recorded fallbacks. |
| `agents` | Also other agents' pins and candidates in the same pool and tier. |
| `all` | Every reachable candidate, ending on `claude`. |

Both `gateway resolve --fallback <mode>` and `agents dispatch --fallback <mode>` accept these modes. A planned fallback
is not necessarily tried: [supervision](agent-runtime.md#supervision) defines when to advance.

## Code mode and abilities

Vendor features that every agent implements differently go through one entry point: an ability, bound per dispatch by
`Bind` in `internal/driver/registry`.

| Ability | What it does | Harness implementation |
| --- | --- | --- |
| `fan_out` | One agent runs several workers at once | A workflow `kind: fan_out` step; fits any runner |
| `code_mode` | The agent writes scripts that call its tools | The harness code-mode extension; needs runner `pi` |
| `code_only` | Every tool call goes through scripts | The same extension; needs runner `pi` |

- `--ability fan_out` (or `=harness`) binds the harness implementation. It is the default because each worker gets its
  own record, route, budget and reviewer; a native fan-out is one dispatch to the harness.
- `=native` binds the dispatch agent's own feature through its switch (`env`, `settings_env`, `config_key`, `rpc`,
  `tool` or `extension`). `=<agent>` binds that agent's feature and resolves a route for it.
- A native row binds only after its live check passed (`verified`), on a runner it lists, and when `direct_only` matches.
  Otherwise the binding is `applied: false` with a reason naming who can serve it, and the dispatch still runs without
  substitution; the record's `abilities` keeps the decision. Check live rows with `claude-code agents abilities`.

## Verbs

Check `claude-code <verb> <subcommand> -h` for exact arguments; the commands below take `--format text|json`.

| Command | Purpose |
| --- | --- |
| `agents dispatch [flags] -- <task>` | Run one task under the supervisor (`--background`, `--dry-run`, `--peer P`). |
| `agents wait\|result\|cancel <id>...` | Wait for, inspect, or stop background dispatches (`--timeout D`). |
| `agents tail [-f] [--text-only] [--tools] <id>` | Stream a dispatch's typed events log. |
| `agents status [--reap] [--dir D] [--peer P]` | List dispatch records; `--reap` marks dead `running` records `lost`. |
| `agents dashboard --tree` / `agents trace [--dir D] [--peer P]` | Dispatch hierarchy (`dashboard --tree`) or timed span tree with token totals (`trace`). |
| `agents abilities\|dashboard\|sync\|codemode` | Abilities, live TUI dashboard, skill sync, code mode. |
| `agents claims\|asks\|failures` | Advisory claims, owner asks, shared failures. |
| `workflow builtins\|inspect\|run\|eval` | List builtins/tools, check stage bindings, execute/stream skills, run evals. |
| `gateway resolve <agent> [--task "..."]` | Preview the lead hop, why it won and why other candidates were skipped. |
| `doctor` | Diagnose path, vault, proxy and remote reachability problems when a route fails. |
| `graph split\|overlaps\|chunks\|impact\|check` | Partition waves, check overlaps, slice scout chunks, blast radius, layers. |
| `memory recall <terms> [--path P] [--max-bytes N]` | Rank memory notes for a brief's context within a byte budget. |
| `plan ready\|tick\|lint` | Ready wave tasks, tick progress/commit/strike, lint naming and index. |
| `review run\|settle\|diff\|simplify` | Single-pass static+LLM review, finding settlement, diff shards, static checks. |
| `remote devices --serve\|--list\|--revoke\|--approve\|--connect\|--peers` | Pair and manage remote hosts reachable via `agents ... --peer <name>`. |

## Headless `dispatch` flags

```text
claude-code agents dispatch [--background] [--agent A] [--provider P] [--profile P]
       [--model M] [--runner R] [--tier T] [--effort E] [--pool P] [--fallback F]
       [--direct] [--role R] [--session ID] [--timeout D] [--max-turns N] [--tools=true|false]
       [--ability K[=V]]... [--workdir D] [--brief <file|->] [--peer NAME] [--dry-run]
       [--format text|json] -- <task>
```

- Multi-brief runs add `--wave`, `--mode goroutines|fan-out|tournament|loop`, `--max-iter`, `--until`,
  `--loop-timeout`, `--fanout-timeout`, `--policy`, `--min-success` and `--provider-slots`, and auto-format/lint on
  finish. Several `--brief` flags without `--wave` default to `--mode goroutines` (barrier-free slots on `after` and
  `owns`); `--mode fan-out` or `--wave` adds wave barriers. The leaf tier's `max_workers` (12)
  run at once, or the sum of `--provider-slots` when that is more. Before the first leaf, the preflight resolves every
  route, checks out the first worktrees and warms Pi workers in them, and prints what it did.
- Route flags apply to one dispatch without changing pins. Pair `--provider` with `--profile`.
- `--workdir` sets the run's working directory (default: current directory); `changed` on the record is read there.
- Tools are on by default (`--tools=true`); the task text is the whole prompt, so put the full brief in it.
- Without `--background`, `dispatch` runs in the foreground, prints `dispatch: <id> status: <s> hop: <n> of <m>` plus
  the answer or partial output, and exits non-zero unless status is `ok`. `--format json` prints `record`, `completion`,
  `hop`, and `tries`. Report the recorded `route` and `reported_model`;
  confirm child dispatches with `agents dashboard --tree`.

## Performance and route efficiency

Apply the repo's latency and token strategies (`docs/reference/core-concepts.md` → Error Handling & Performance, and
[latency-optimization.md](latency-optimization.md) for the eval-first loop, bottleneck decision matrix, and live
Anthropic-vs-Databricks wire support table):

- **Right-size tier and effort:** use `--tier fast` (and `--effort low|medium`) for mechanical edits, extraction, or
  read-only sweeps; reserve `standard` for normal edits and `deep`/`frontier` for complex architecture or high-risk
  reviews.
- **Batch small independent work:** combine closely related read-only queries or small checks into one brief or one
  multi-target CLI call (`graph impact a b c`, `graph symbol x y`) instead of N separate dispatches.
- **Prefer parallel DAGs and fail-fast:** run independent stages concurrently (`workflow run --concurrency N`) and set
  `--parallel-policy fail_fast` when one stage failure invalidates siblings.
- **Stream light and bound budgets:** use `--format stream --text-only` (with `--buffer-size` / `--flush-interval` for
  batch vs interactive consumers) and `agents tail -f --text-only`; pair `--timeout` with `--max-turns` for Signal + Stop
  pacing on `--runner pi` ([latency-optimization.md](latency-optimization.md#4-harness-mappings)).
- **Declare only needed MCP servers:** workflow skills mount MCP tools lazily from `uses: [mcp:<name>]`; omit unused
  MCP entries so startup pays zero connection cost.

## Procedure

Resolve the current route rather than inferring availability from an old run. Preview both route and ability bindings:

```bash
claude-code agents dispatch --dry-run --agent codex --ability fan_out=copilot -- "<task>"
```

Run the dispatch without `--dry-run`, then [check the return](prompts.md#checking-a-return).
