# Agents and Models: What Runs Where

Role selection and dispatch: `../SKILL.md` → Leaf types. Flags: [agent-verbs.md](agent-verbs.md). Routing and
fallback: [cost-routing.md](cost-routing.md).

## Live sources

- `claude-code gateway resolve <agent> [--model M] [--tier T] --task "<one line>"` prints the route a dispatch would
  take on this machine: the lead hop, why it won (`agent pin`, `tier/pool rotation`, `explicit request`) and every
  skipped candidate with its reason. Read it before assuming a model or family.
- `claude-code agents abilities` lists each agent's native fan-out and code-mode rows and whether each has passed a
  live check.
- `claude-code doctor` checks paths, the vault, the proxy and remote reachability when a route fails for no visible
  reason.
- Do not infer availability, pins or speed from an old run: resolve the route and try a representative task.

## Roster

| Role file | Use for |
| --- | --- |
| `agents/Implementer.md` | Owned edits in one lane, verified with build, vet, `graph check` and a live check |
| `agents/Researcher.md` | Read-only mapping of symbols, call graphs, layers and prior art |
| `agents/Plan.md` | A dated plan in the `docs/templates/plan.md` shape |
| `agents/Reviewer.md` | A fresh-context review of a diff or plan, with a verdict |

A role file is who; the route (agent, model, tier) is chosen per dispatch.

## Agent by job

- **claude:** the default `--agent`; authoring and in-repo edits.
- **codex:** a second family for review and plan vetting, and delegated edits.
- **copilot:** runs through its SDK (`--runner sdk`); mechanical edits and repairs. Its native fan-out is the SDK's
  fleet call, listed but not yet live-checked.
- **gemini:** runs on the `agy` CLI; research and wide codebase sweeps. No native ability is recorded.
- **opencode:** a warm `opencode serve` pool (`--runner serve`) or `opencode run` (`--runner cli`); code and docs.
- **pi** is a runner: `--runner pi` runs any of the five through Pi, and it is the runner the harness code-mode
  implementation needs.

A reviewer comes from a family other than the author's; `claude-code review loop --author-family <f>` picks them.

## Execution surfaces

The driver for each agent and runner is in `internal/driver/<agent>` ([agent-runtime.md](agent-runtime.md) →
Drivers). When a task depends on a boundary (a runner, a native feature, direct-only routes), check the driver's
`Runners()` and `Abilities()` rather than assuming.

## Per-call routes

`--provider <p> --profile <profile>` (they travel together), `--model <m>` or `--tier <t>` on `agents dispatch`
choose the route for one call without changing any pin. Report the route the record shows (`route` and
`plan.hops`), not the one you asked for.
