# Dispatch records, events and status words

## Where a dispatch's record and events live

The supervisor (`internal/dispatch/exec`) writes into the record directory it is built with:

- `<dispatch id>.json`: the `Dispatch` record (`schema: 2`), rewritten atomically at start, at each hop start and
  at the end.
- `<dispatch id>.events.jsonl`: one stream envelope per line, appended as events arrive; kinds are `text`,
  `thinking`, `tool_use`, `tool_result`, `usage`, `status`, `error` and `done`.
- `<dispatch id>.sock`: a held live session's local socket, in the live registry's directory
  (`internal/dispatch/live`).

Record values never include environment values: `launch.env_names` lists names only.

## Record fields to read on a return

| Field | Read it for |
| --- | --- |
| `status`, `error_kind`, `error` | How the attempt ended |
| `fail_kind` | `availability` for a retryable error kind, `canceled` for a cancel |
| `limit` | Which budget cut it off (`budget`, `limit`, `observed`, `unit`, `reason`) |
| `plan.hops` | Every route hop tried, in order, with how each ended (`not started`, `failed: rate_limit`, ...) |
| `route` | The hop whose outcome the record holds |
| `abilities` | Each `AbilityPlan`: `asked`, `used`, `applied`, `reason` |
| `partial_output` | Streamed text and thinking from an attempt that did not end `ok` |
| `changed` | Paths from `git status --porcelain` in the workdir at the end |
| `trace` | `run`, `order`, `stage`, `step`, `dispatch`, `parent`, `lane`, `takeover_of` |
| `session_id`, `cwd`, `pid`, `pid_start` | What a takeover or the reaper uses |

The `Completion` handed to the owner adds `answer`, `handback` (the agent's parsed report), `verify` (a harness
check), `findings_open` (absent means unjudged; zero means judged clean) and `children_running`.

## Status words

One vocabulary per kind, from `internal/core/status` and `internal/core/meter`:

- **Dispatch status** (one attempt, event, tree row): `running`, `ok`, `failed`, `canceled`, `lost`.
- **Error kind** (a failed attempt): `auth`, `rate_limit`, `transient`, `fatal`, `quota`, `timeout`, `canceled`,
  `usage`, `schema`, `context`.
- **Budget** (what cut it off): `deadline`, `stall`, `idle`, `output`, `context`, `tokens`, `cost`, `turns`,
  `spend`, `children`, `depth`, `leaves`.
- **Fail kind** (what a failure blames): `availability`, `quality`, `policy`, `canceled`.
- **Work status** (run, order, stage, step): `pending`, `ready`, `blocked`, `running`, `passed`, `failed`,
  `stopped`, `skipped`, `canceled`.
- **Hand-back status** (the agent's own report): `DONE`, `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`, `BLOCKED`.
- **Check verdict** (a harness check): `pass`, `fail`, `not_run` (with a reason).
- **Review verdict** (a review round): `SHIP`, `FIX REQUIRED`, `BLOCK`, `unjudged`.
- **Disposition** (what the owner did with a completion): `accepted`, `stale`, `duplicate`, `invalid`.

Rules that follow from the types:

- A dispatch status is the attempt's end, not the step's verdict: an `ok` attempt whose diff fails your check makes
  the step `failed`.
- `lost` means the supervising process died with the record still `running`; a late writer may still move it to
  `ok` or `failed`.
- Takeover notes on the result (`prior_running`, `prior_ok`, `no_cutoff`) report an unusual takeover; an empty note
  means the prior was cut off by a stall, idle or deadline budget.
