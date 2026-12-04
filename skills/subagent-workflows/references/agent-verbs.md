# Choosing and dispatching an agent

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

## Verbs

Check `claude-code <verb> <subcommand> -h` for exact arguments; the commands below take `--format text|json`.

| Command | Purpose |
| --- | --- |
| `agents dispatch [flags] -- <task>` | Run one task under the supervisor; the task text follows `--`. |
| `agents dispatch --dry-run ...` | Print the route plan and every ability binding; run nothing. |
| `agents abilities` | Every agent's native ability rows and the harness implementations, with `verified`. |
| `agents status [--reap] [--dir D]` | List dispatch records; `--reap` marks dead `running` records `lost`. |
| `agents tree [--dir D]` | Print the dispatch tree from the records, children under parents. |
| `gateway resolve <agent> [--task "..."]` | Preview the lead hop, why it won and why other candidates were skipped. |
| `doctor` | Diagnose path, vault, proxy and remote reachability problems when a route fails. |
| `graph split <path>...` | Partition scope into waves of disjoint parts with `owns` lists. |
| `graph overlaps --tasks <file\|->` | List cross-task import, call and co-change overlaps (`[{"id","owns"}]` input). |
| `graph chunks <path>...` | Slice packages into declaration-aligned reading chunks for scouts. |
| `graph impact <target>\|--diff <rev>` | Blast radius; `--with-notes` adds memory notes citing it. |
| `memory recall <terms> [--path P]` | Rank memory notes for a brief's context. |
| `plan ready <plan>` | Tasks whose dependencies are done, in declaration order. |
| `plan tick <plan> <id> [--sha S \| --strike WHY]` | Mark a task in progress, done with its commit, or canceled. |
| `plan lint` | Report plan naming and index findings; exits 0 on findings. |
| `review diff <base>..<head> [--context]` | Committed file diffs, patch id and reviewer shards. |
| `review loop --base B --head H --author-family F` | Fresh other-family reviewers; prints the ledger. |
| `coord msg\|claims\|asks\|failures` | Messages, advisory claims, owner asks, shared failures. |

## Headless `dispatch` flags

```text
claude-code agents dispatch [--agent A] [--provider P] [--profile P] [--model M]
       [--runner R] [--tier T] [--ability K[=V]]... [--workdir D] [--dry-run]
       [--format text|json] -- <task>
```

- `--runner` is `cli`, `pi`, `serve`, `sdk`, `http` or `auto`; `--tier` is `fast`,
  `standard`, `deep` or `frontier`. Route keys: [dispatch-policy-details.md](dispatch-policy-details.md).
- Route flags apply to one dispatch without changing pins. Pair `--provider` with `--profile`;
  see [model precedence](agent-runtime.md#model-precedence) for how the planner handles overrides.
- `--ability K[=V]` asks for `fan_out`, `code_mode` or `code_only`; `V` is `harness` (the default), `native` or an
  agent name. A binding that cannot apply prints `applied: false` with a reason, and the dispatch still runs.
- `--workdir` sets the run's working directory (default: the current one); `changed` on the record is read there.
- Tools are on for every dispatch; the task text is the whole prompt, so put the brief in it.
- The verb runs in the foreground: it prints `dispatch: <id> status: <s> hop: <n> of <m>`, then the answer or the
  partial output, and exits non-zero unless the status is `ok`. `--format json` prints the full result: `record`,
  `completion`, `hop` and `tries`.

## Procedure

Resolve the current route rather than inferring availability from an old run. Use a representative task to judge
speed. To preview both the route and the ability bindings without starting a dispatch:

```bash
claude-code agents dispatch --dry-run --agent codex --ability fan_out=copilot -- "<task>"
```

The preview shows the route, each `ability:` line with `asked`, `used`, `applied` and a `reason`, and a `via route`
for an ability served by another agent.

Run the dispatch without `--dry-run`, then [check the return](prompts.md#checking-a-return).
