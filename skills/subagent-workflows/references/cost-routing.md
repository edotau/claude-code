# Cost Routing and Cross-Model Dispatches

Serves `../SKILL.md` Phase 0 (shape) and Phase 2 (dispatch). A dispatch bills the route's profile: delegate when it
is cheaper or gives a wider view; integration and the final checks stay with the main session.

## Dispatch and routing

Use the machine's own pins; pass an explicit route or model only when the task calls for one. Never hardcode a
profile name: read it from `gateway resolve` or the input. One dispatch runs one task.

- **Preview:** `claude-code gateway resolve <agent> --task "<one line>"` prints the hops in order with their role
  (`lead`, then fallbacks), the reason each won, and every skipped candidate with its gate (`mode`, `model`,
  `unserved`, health).
- **Tier:** `--tier fast|standard|deep|frontier` picks from the tier's rotation instead of the agent's pin; with no
  tier the planner classifies the task text, so word the task for its real size.
- **Model:** `--model <id>` names a plain model id (no route prefix). It is never swapped for another; an unserved
  one fails with the served ids.
- **Runner:** `--runner pi` runs the agent's route through Pi; `serve` and `sdk` select opencode's server pool and
  copilot's SDK.

## Fallback

The route planner (`internal/provider/routing/pick`) admits hops by the request's fallback mode:

| Mode | Hops admitted after the lead |
| --- | --- |
| `none` (default) | None: the lead hop only, and the run fails with the reason when it cannot start |
| `pin` | The agent's own pin and its recorded fallbacks |
| `agents` | Also other agents' pins and candidates in the same pool and tier |
| `all` | Every reachable candidate, ending on `claude` |

`gateway resolve --fallback <mode>` previews each. `agents dispatch` has no fallback flag and uses the default.

When a plan has several hops, the supervisor moves to the next only when a hop never started, stalled before any
output, or failed with a retryable kind (`auth`, `rate_limit`, `quota`, `transient`, `timeout`). The record's
`plan.hops` lists every hop tried and how it ended; `route` names the one whose outcome the record holds.

## Verify and compare

- Report what ran from the record (`route`, `reported_model` when the agent states one), not what was asked.
- A leaf told to use another agent that did the work itself skipped the dispatch: `claude-code agents tree` shows
  whether a child dispatch exists under it.
- Tally per agent and status with `claude-code agents status --format json`.
