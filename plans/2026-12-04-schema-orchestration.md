# Plan: Orchestration schema (run, order, stage, step, dispatch)

Suggested slug: schema-orchestration

Date: 2026-12-04. Snapshot: `c2aa14027` (line numbers drift; type and function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Design only. No code changes, no tasks yet (approval stop 1 covers sections 1–7 and the decisions in section 7).
Paths are relative to `/Users/edotau/.claude/`; `I/` = `internal/`.

## Context

**Goal.** Owner, 2026-12-04: "a strong typed schema with indices for each stage/step"; "I want to know every schema
and type value to be defined and that I can follow through a DAG"; "what Markdown or YAML you would consider and
why"; "one schema all the way through, no leaking of envs, creds, wrong tool"; "the model routing needs to be well
structured"; the key is "reusability", not naming.

**Out of scope.** Memory (A1), hooks (A2), credentials and the provider registry (A3), capabilities and vendor
config (the parent plan's sections 3 and 4). This area consumes `route.Resolved` and capability ids from those.

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| A stage/step has a stable index today | **Wrong** | `findTask` resolves `#N` by list position (`I/dev/plans/doc.go:98-110`); `LeafID(slug, id)` builds `<slug>-W.k` (`I/agent/waves/launch.go:54`); `PlanLane.ID` is `lane-<N.M>` |
| The first number of `Phase W.k` has one meaning | **Wrong** | `waveID` reads it as the wave (`I/dev/plans/waves.go:67`); `PartitionPlan` says "phase numbers are not waves" (`partition_plan.go:53`) |
| `Blocked by` has one parser | **Wrong** | `blockers` keeps an unresolved word as prose and still returns the ids it found (`waves.go:165-179`); `blockerIDs` returns `false` for the whole value on one unresolved word (`ready.go:233-260`) |
| Work status is one enum | **Wrong** | `pipeline.Status` passed/failed/stopped (`I/agent/pipeline/runner.go:14-20`); `WaveState*` passed/failed/running, `LeafStateOK`/`skipped` (`I/agent/waves/state.go:24-30`); record `running\|ok\|error\|partial\|stalled\|quota` + derived `lost` (`I/agent/record.go:56,150`); tree `finished`/`stale` (`I/agent/tree/tree.go:335-339`); reviewer `completed`/`not run` (`I/dev/review/loop/reviewround.go:39`) |
| The hand-back is one type | **Wrong** | `wire.Handback` (`I/agent/wire/envelope.go:134`) and `contract.Result` (`I/platform/contract/contract.go:227`) both carry status, summary, unfixed, tests, method |
| Envelope `provider` holds a provider | **Wrong** | "the profile that answered" (`wire/envelope.go:87`); same on `wire.Result.Provider` and `Record.Provider` |
| `Pipeline.After` is read | **Wrong** | declared `pipeline.go:13`; no reader under `I/agent/pipeline` or `I/agent/ask` (`git grep '\.After\b'` empty) |
| Plans, dispatch records and contracts share a root id | **Wrong** | `Record` has `parent`, `task_id`, `batch_id`, `plan_task` (`record.go:105-107,119`); `Contract.Scope` has `plan` (absolute path) and `plan_task` (`contract.go:195-196`); waves state is keyed by `sha256(plan path)[:8]` (`I/agent/waves/run.go:232`) |
| A typed effort and agent enum exists to reuse | Holds | `agentid.Effort` minimal…max (`I/routing/agentid/agentid.go:82-87`); agent names `agentid.go:15-20` |
| A YAML decoder is already a direct dependency | Holds | `go.yaml.in/yaml/v4` (`go.mod:15`) |
| Contract state has typed transitions | Holds | `guard`, `Start`, `AddChild`, `Reassign` (`I/platform/contract/lifecycle.go`) |
| Cancel and re-send claims have typed edges | Holds | `cancelEdges`, `claimEdges` (`I/agent/contract_state.go:38-45,160-166`) |
| A reviewer that did not run is already distinct | Holds | `run.Status = "not run"` after one retry (`reviewround.go:807-822`); unparsable findings compute `unjudged`, never `SHIP` (`reviewjson.go:315`) |

**Approaches.**

- DECISION: one small stdlib-only package, `I/platform/orch`, holds every id type, status enum, the `Trace`
  struct and the graph records. Every existing record embeds `Trace` and `route.Resolved` instead of its own
  subset. Existing files keep their paths and gain a schema bump.
- DECISION: identity is authored keys, never positions. Each level's key is a name the author wrote once; the
  full id is the path of keys under a run id. Position (`#N`) becomes a display ordinal that no record stores.
- DECISION: definition and state are separate carriers. The plan Markdown carries what a person or model
  authors; a run directory under `state/harness/runs/` carries what Go writes. The checkbox, sha and strike
  (R1, R2) stay in the Markdown as a projection of the state log.
- Rejected: hierarchical dispatch ids (`<step>@<n>`) — the dispatch id names three files, the contract and every
  `agents wait|result|cancel` argument; a `trace` reference gives the same traceability with no rename.
- Rejected: all task attributes in frontmatter — a 92-task plan puts about 650 lines of YAML above the Context.
- Rejected: adopting Orca's or noodle's status words as is — section 6 shows each maps onto fewer of ours.

## 1. Type catalog

Notation: `field  GoType  req|opt  — meaning`. JSON keys are snake_case of the field name unless shown. `stamp` =
`20060102T150405.000` in UTC (the format `I/agent/record.go:501` already uses). All `time.Time` fields are RFC3339
UTC; the `int64` unix `ts` fields of today's logs become `at time.Time` at their next schema bump.

### 1.1 Ids (`I/platform/orch/ids.go`)

Every id is `type X string` with `Parse*`, `Validate` and `String`. A key is one path segment; an id is a path.

| Type | Format | Example | Replaces |
| --- | --- | --- | --- |
| `PlanID` | `YYYY-MM-DD-<slug>`, slug `[a-z0-9][a-z0-9-]*`; the plan file stem, also stored in frontmatter `id` | `2026-12-04-schema-orchestration` | plan identified by absolute path (`Contract.Scope.Plan`, `waves.State.Plan`, the `hash8` dir) |
| `RunID` | `run-<stamp>-<6hex>` | `run-20261204T081500.000-3fa2c1` | `batch-<stamp>-<6hex>` (`ask/batch.go:151`), `loop-…` (`ask/loop_state.go:75`), `review-…` (`reviewround.go:143`), `partition-<stamp>` slug (`waves/partition.go:458`), waves dir `<slug>-<hash8>`. `ParseRunID` reads the three old prefixes |
| `OrderKey` | `<phase>.<n>[a-z]`, `R<n>`, or a slug `[a-z][a-z0-9-]*` for an ad-hoc order; unique in a plan, never reused, never renumbered | `2.1`, `2.1a`, `R3`, `fix-login` | `Phase N.M[a]`, `N.M[a]`, `R3`, wave `W.k`, partition `1.k`/`2.j`, positional `#N` (`Task.ID`, `WaveTask.ID`, `Spec.ID`, `LeafState.ID`, `batchLine.ID`) |
| `OrderID` | `<RunID>/<OrderKey>` | `run-20261204T081500.000-3fa2c1/2.1` | `<slug>-W.k` as envelope `task_id`; `Record.TaskID`; `Record.PlanTask` |
| `StageKey` | `[a-z][a-z0-9-]*`, unique in an order | `execute`, `test`, `review`, `repair` | `pipeline.Stage.ID` (free string) |
| `StageID` | `<OrderID>/<StageKey>` | `…-3fa2c1/2.1/review` | none (stages have no persisted identity today) |
| `StepKey` | `[a-z][a-z0-9-]*`; a fan-out member's key, or `main` for a single-step stage | `main`, `gemini`, `copilot` | `pipeline.Dispatch.ID`, `ExecRequest.DispatchID` (a member name, not a dispatch id), `reviewerRun.ID` |
| `StepID` | `<StageID>/<round>.<StepKey>`, round 1-based | `…/2.1/review/2.gemini` | none |
| `DispatchID` | `<stamp>-<agent>` (unchanged) | `20261204T081502.117-codex` | same format; now a named type everywhere (`Record.ID`, `Envelope.DispatchID`, `LeafState.DispatchID`, `Contract.ID`, `Holders`) |
| `HopRef` | `<DispatchID>#h<n>`, n 1-based | `20261204T081502.117-codex#h2` | index into `Record.Attempts` / `Envelope.Hops` |
| `ContractID` | equals the owner's `DispatchID` (unchanged) | `20261204T081502.117-codex` | `Contract.ID`, `Parent`, `Children` strings |
| `GateKey` / `GateID` | `D<n>` / `<PlanID>#D<n>` | `D2` / `2026-12-04-schema-orchestration#D2` | `idDecision` regex (`plans.go:73`), the `ownerGate` regex (`ready.go:55`) |
| `FindingKey` / `FindingID` | `<StepKey>-<round>-<n>` (unchanged) / `<StageID>#<FindingKey>` | `gemini-1-2` / `…/2.1/review#gemini-1-2` | `roundFinding.ID`, `suppressedFinding.SettledID` |
| `LaneName` | `[a-z0-9][a-z0-9._-]{0,63}`; a plan order's lane is `<plan slug>-<OrderKey>` built by one function | `schema-orchestration-2.1` | `<slug>-W.k` lane names, `lane-<N.M>`, `State.Collector` |
| `GroupKey` | the lowest `OrderKey` of an ownership-overlap component | `2.1` | `PlanLane.ID` (`lane-<N.M>`) |
| `ChatName` / `MessageID` | existing `chatNameRe` / `<ChatName>#<seq>` | `plan-schema#14` | `Message.Seq` alone |
| `AskID` | `<session slug>#<4hex>` | `a1b2c3d4#9f3a` | `Ask.ID` (4 hex, unique only inside a session file) |
| `QueueRef` | `refs/land-queue/<target>/<20-digit ns>-<lane>` (unchanged; `refs.QueueRef`) | `refs/land-queue/main/01796372100000000000-schema-orchestration-2.1` | same |

Index scheme in one line: `RunID / OrderKey / StageKey / round.StepKey`, then `DispatchID` by reference with an
attempt number. A relative reference inside one run drops the run (`2.1/review/2.gemini`); every CLI verb that takes
a task today accepts that suffix form. `#N` stays accepted as input and is resolved to an `OrderKey` before anything
is stored.

### 1.2 Trace (`I/platform/orch/trace.go`)

`Trace` — where a record sits in the hierarchy; embedded by every record below so any record traces to its root.
Replaces `Record.{Parent, Depth, TaskID, BatchID, PlanTask, RetryOf, TakeoverOf}` as separate strings,
`Envelope.{TaskID, BatchID}`, `Contract.Scope.{Plan, PlanTask}`, `launchLine.PlanTask`, `batchLine.PlanTask`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `plan` | `PlanID` | opt | the plan the run executes; empty for an ad-hoc run |
| `run` | `RunID` | opt | the root; empty only for a dispatch launched outside any run (see D4) |
| `order` | `OrderKey` | opt | required when `run` is set |
| `stage` | `StageKey` | opt | required with `order` on stage-level and lower records |
| `round` | `int` | opt | 1-based check round; 0 on stage-level records |
| `step` | `StepKey` | opt | required on step-level and lower records |
| `attempt` | `int` | opt | 1-based attempt of the step this dispatch is; 0 for a sub-dispatch (a child a leaf launched) |
| `dispatch` | `DispatchID` | opt | set on dispatch-level records |
| `parent` | `DispatchID` | opt | the dispatch that launched this one |
| `root` | `DispatchID` | opt | top of the `parent` chain; the trace root when `run` is empty |
| `retry_of` | `DispatchID` | opt | the earlier attempt this one re-sends |
| `takeover_of` | `DispatchID` | opt | the cut-off carried child this one finished |

Methods: `OrderID()`, `StageID()`, `StepID()` build the path ids; `Child(dispatch)` derives a sub-dispatch trace by
copy (same pattern as `Overlay.Derive`).

### 1.3 Route (`I/routing/route`)

`Resolved` — the one route a dispatch or hop runs on, fully explicit, no ambient lookups. Name and base shape are the
parent plan's (`Interface` §1); this area fixes its field types. The request side stays `agentconfig.Overlay` (R36:
launch overlay and dispatch `--overlay`; no third schema), so the pair is: `Overlay` asks, `Resolved` answers.

| Field | Go type | Req | Values / meaning |
| --- | --- | --- | --- |
| `agent` | `agentid.Agent` (named string) | req | `claude`, `codex`, `copilot`, `gemini`, `opencode` — the CLI asked for. Never `pi` (a runner). `coworker` is retired and is not a value anywhere in this schema (§6) |
| `provider` | `route.Provider` | req | `anthropic`, `databricks`, `github`, `google`, `magnitude`, `openai` (`route.Providers`, `route.go:16`) — the endpoint platform |
| `profile` | `route.Profile` | req | a registry row name (the account); never `auto` in a resolved route |
| `endpoint` | `string` | opt | `proxy`, `direct`, `<team>`, `<team>:<id>` or an https URL (`checkEndpoint`) |
| `identity` | `route.Identity` | opt | `user` (the person's login), `sp` (service principal); Databricks only |
| `account` | `string` | opt | GitHub account login; GitHub only |
| `host` / `remote` | `string` | opt | ssh host the run executes on / the remote it reaches; exclusive |
| `model` | `route.Model` | req | plain model id, never `<row>:<model>` |
| `effort` | `agentid.Effort` | opt | `minimal`, `low`, `medium`, `high`, `xhigh`, `max` (`agentid.go:82-87`); empty = the model takes none |
| `wire` | `route.Wire` | req | `anthropic` (Messages), `openai` (chat completions), `responses` (OpenAI Responses), `gemini`, `serving` (Databricks serving endpoint) |
| `runner` | `route.Runner` | req | how the dispatch is executed: `cli`, `serve`, `pi`, `sdk`, `http` — values, evidence and alternatives in §8. `auto` is a request value only (`route.Runners`, `settings.go:22-24`) |
| `window` | `int` | opt | context tokens the model was launched at; 0 unknown |

`Resolved` embeds today's `route.Target` (`Route` + `Model`), so `Label()`, `Validate()` and `CheckScoped()` carry
over. The 17 route carriers and what each becomes:

| Today | Becomes |
| --- | --- |
| `agentconfig.Overlay` | stays: the request schema |
| `route.Route`, `route.Target` | stay, embedded in `Resolved` |
| `ask.runConf` (`ask/conf.go:12`) | holds an `Overlay` for route keys; no `profile, provider, model, effort, runner` strings of its own |
| `agent.RouteReq` (`route.go:587`) | `Ask Overlay` + flags; drops `Agent, Model, Profile, Provider` strings |
| `agent.RunOptions` `Provider`, `Route`, `CellRoute`, `Account` | one `Route route.Resolved` |
| `agent.Dispatch` (`route.go:27`) | embeds `Resolved`; keeps its private pick flags |
| `router.Candidate` (`pick.go:37`) | embeds `Resolved` (profile and model may be empty before the pick completes — the one place a partial value is legal, marked by `State`) |
| `agent.RoutePlan` (`routeplan.go:90`) | stays as the routing decision record; `Admitted`, `Agents`, `Local` become `[]Resolved` in fallback order |
| `providers.Target` (`resolve.go:17`) | internal to the registry; `ToResolved(agent, runner)` is its only exit |
| `agent.WireRoute` (`engine.go:146`) | built from `Resolved` + the credential handle; `Dialect` is `Resolved.Wire` |
| `agent.Settings` | reads `Resolved` for its route keys |
| `wire.Hop` | embeds `Resolved` (drops `Agent, Account, Profile, Model, RunFor`) |
| `waves.Spec`, `waves.Worker`, `waves.launchLine` | carry `Ask Overlay`; `Worker.Row` uses `Resolved.Label()` |
| `ask.batchLine` | `route` key holding an `Overlay`; `agent`, `profile`, `model` keys read for one schema version |
| `plans.WaveTask` | `Route Overlay` (from the task block's `route:`), dropping `Agent`, `Profile`, `Leaf` |
| `ask.DispatchAnswer`, `agent.StoredOverlay`, `tree.Dispatch`, `contract.Party` (`agent`, `tier`, `runner`) | embed or reference `Resolved` |

`Tier` (`fast`, `standard`, `deep`, `frontier`) stays a request input on the overlay (`tier` key); it picks a model
and is recorded on the `RoutePlan`, never on `Resolved`.

### 1.4 Graph records (`I/platform/orch/graph.go`)

**`Run`** — one namespace of work: a plan execution, a batch, a pipeline file, a review loop. Replaces
`waves.State`, the batch id, the loop state header, `pipeline.RunResult`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `run` format version |
| `id` | `RunID` | req | |
| `kind` | `RunKind` | req | `plan` (orders from a plan file), `batch` (`dispatch --batch` lines), `pipeline` (an order file), `review` (a standalone review loop), `loop` (`dispatch --loop`) |
| `plan` | `PlanID` | opt | required for `kind: plan` |
| `plan_path` | `string` | opt | absolute path at launch, for finding the file; identity is `plan` |
| `repo` | `string` | req | main checkout root |
| `base` | `string` | req | `git rev-parse HEAD` at launch (`waves.State.Base`) |
| `owner` | `string` | req | session id of the session that owns the run's status |
| `rev` | `int` | req | graph revision; +1 each time the definition is re-read from an edited plan |
| `created` | `time.Time` | req | |
| `orders` | `[]Order` | req | definitions, in declaration order |
| `edges` | `[]Edge` | req | every dependency, authored and computed |
| `groups` | `[]Group` | opt | ownership-overlap components (`GroupKey`, member keys, shared paths) — replaces `PlanLane`, `PlanPartition.Hot` |
| `waves` | `[][]OrderKey` | req | computed from `edges` by `partitionScheduleWith` (Kahn); never authored |
| `collectors` | `[]Collector` | opt | `{phase string, lane LaneName, members []LaneName}` — the one collector model, replacing `State.Collector`, `PlanCollector`, the `--collapse` flag's implicit lane |
| `gate` | `string` | opt | the wave gate command (frontmatter `gate`; today the first `bash` fence under `## Phases`) |
| `dirty` | `map[string]string` | opt | path → fingerprint of files dirty at launch (`waves.State.Dirty`) |

**`Order`** — one task: a unit of work with an ordered list of stages, run in one lane. Replaces `plans.Task`
(definition half), `plans.WaveTask`, `plans.ReadyTask`, `pipeline.Pipeline`, `waves.Spec`, `ask.batchLine`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `key` | `OrderKey` | req | |
| `title` | `string` | req | |
| `phase` | `string` | opt | grouping label (the key's first number for plan orders); names a collector, orders nothing |
| `owns` | `[]string` | opt | repo-relative paths; required for an order whose flow has a writing stage |
| `after` | `[]OrderKey` | opt | orders that must be `passed` first (authored `blocked_by` edges) |
| `gates` | `[]GateKey` | opt | decisions that must be `answered` first |
| `hold` | `string` | opt | prose only the owning session can lift (today `WaveTask.BlockedText`) |
| `flow` | `string` | opt | name of the stage template; default `code` |
| `stages` | `[]Stage` | req | resolved from `flow` at decode; authored only in an order file |
| `route` | `agentconfig.Overlay` | opt | route request every stage derives from (`Pipeline.Overlay`) |
| `lane` | `LaneName` | opt | set when the lane is created |
| `base_ref` | `string` | opt | `Pipeline.BaseRef` |
| `verify` | `string` | opt | command run on the landed commit before the tick |
| `findings` | `string` | opt | `<report path>#<key>` |
| `brief` | `string` | opt | brief file path |
| `manual` | `bool` | opt | a verifier only the owning session runs (`W.V`); never launched |
| `inline` | `bool` | opt | the owning session does it in context (`Agent: in-context`) |

**`Stage`** — one phase of an order with one purpose. Replaces `pipeline.Stage`, `pipeline.RepairLoop`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `key` | `StageKey` | req | |
| `kind` | `StageKind` | req | `skill` (an agent runs a skill or prompt), `builtin` (a named Go handler such as `gate.static`) — replaces the Skill XOR Builtin rule |
| `use` | `string` | req | the skill name or builtin name |
| `prompt` | `string` | opt | |
| `read_only` | `bool` | opt | pins `base..<head sha>`; required when `steps` has more than one member |
| `route` | `agentconfig.Overlay` | opt | delta over the order's route |
| `routes` | `[]agentconfig.Overlay` | opt | ordered fallback deltas for a single-step stage |
| `steps` | `[]StepDef` | opt | fan-out members `{key StepKey, focus string, routes []Overlay}`; absent = one step `main`. Replaces `FanOut []Dispatch` |
| `on_fail` | `*Repair` | opt | `{max_rounds int, stage StageKey, scope RestartScope}` — `stage` names a sibling stage with `repair: true`; replaces the nested `RepairLoop.Repair` |
| `repair` | `bool` | opt | this stage runs only as another stage's repair |
| `uses` | `[]string` | opt | capability ids (parent plan §3) |

`RestartScope`: `stage` (re-run every step of the failed stage: today's behaviour and the default), `step` (re-run
only the steps that did not pass), `rest` (re-run the failed stage and every later stage of the order).

**`Step`** — one member of one round of a stage; the unit a dispatch attempts. Runtime only (never authored);
replaces `pipeline.DispatchResult`, `waves.LeafState`, `reviewerRun` identity.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `trace` | `Trace` | req | through `step` |
| `status` | `WorkStatus` | req | |
| `attempts` | `[]DispatchID` | req | in order; the last is the one that counts |
| `outcome` | `*Completion` | opt | of the last attempt |

**`Edge`** — one typed dependency.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `from` / `to` | `string` | req | `to` waits on `from`; an `OrderKey`, `<OrderKey>/<StageKey>` or `GateKey` per `kind` |
| `kind` | `EdgeKind` | req | see below |
| `source` | `EdgeSource` | req | `authored` (from the plan), `computed` (ownership, codegraph, flow) |
| `evidence` | `string` | opt | the shared path, the importing symbol, the frontmatter key |

`EdgeKind`: `blocked_by` (authored `after`), `gate` (decision → order), `overlap` (two orders own a common path;
serialised in one group, in declaration order), `indirect` (codegraph one-hop blast radius; orders the waves, does
not merge lanes unless `--group-indirect`), `sequence` (stage → next stage of the same order), `repair` (stage →
its repair stage, taken only on `failed`), `stacked` (lane based on another lane's tip; mirrors
`refs/lanes/<lane>/parent`), `collect` (order's lane → its phase collector).

**`Transition`** — one line of a run's log; the only way a work status changes.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `run-log` version |
| `seq` | `int64` | req | 1-based, dense |
| `at` | `time.Time` | req | |
| `trace` | `Trace` | req | the node that changed (run, order, stage or step level) |
| `kind` | `NodeKind` | req | `run`, `order`, `stage`, `step`, `gate`, `lane` |
| `from` / `to` | `string` | req | a value of that kind's status enum |
| `by` | `Actor` | req | `owner` (the run's owning session), `dispatch` (the child itself), `reaper`, `land`, `person` |
| `why` | `string` | opt | a stop reason token (`rounds`, `churn`, `dep-failed`, `canceled`, …) or a gate answer |
| `completion` | `*Completion` | opt | on a step's terminal transition |
| `disposition` | `Disposition` | opt | required with `completion`: `accepted` (its dispatch is the step's current attempt; the status changes), `stale` (a superseded attempt; logged, changes nothing), `duplicate` (already applied), `invalid` (ids do not match the step) |
| `sha` | `string` | opt | on an order's `passed`: the landed commit |

**`Completion`** — what ended a step attempt; carries both ids (Orca's `worker_done`). Replaces `waves.Envelope`,
`pipeline.StageOutcome`, `pipeline.StageResult`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `trace` | `Trace` | req | `order`…`step`, `attempt` and `dispatch` all set |
| `status` | `DispatchStatus` | req | how the process ended |
| `error` | `*Error` | opt | `{kind ErrorKind, message string}` |
| `budget` | `Budget` | opt | the limit that ended it |
| `route` | `route.Resolved` | req | the route that answered (or was last tried) |
| `handback` | `*Handback` | opt | absent when the agent returned none |
| `verify` | `*Check` | opt | the harness's own verify run |
| `findings_open` | `*int` | opt | nil = not judged; 0 = judged, none |
| `changed` | `[]string` | opt | files the attempt changed |
| `usage` | `*Usage` | opt | |
| `at` | `time.Time` | req | |

`findings_open` is a pointer on purpose: a reviewer that did not run has `nil`, which no reader can mistake for 0.

### 1.5 Hand-back and checks

**`Handback`** — the agent's own typed report. One type; replaces `wire.Handback` and `contract.Result`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `status` | `HandbackStatus` | req | `DONE` (finished, nothing open), `DONE_WITH_CONCERNS` (finished, `unfixed` lists doubts), `NEEDS_CONTEXT` (cannot proceed without an answer; becomes a `question` message), `BLOCKED` (cannot proceed; names what blocks) |
| `summary` | `string` | req | outcome and observable proof |
| `unfixed` | `[]string` | req | empty list when none |
| `tests` | `Tests` | opt | `judged` (reasoned, not run), `executed` (ran), `unknown` |
| `method` | `Method` | opt | `solo`, `fleet` (sub-contracted) |
| `changes` | `[]Change` | req for a writing step | `{file, line, what, assumption}` (unchanged) |
| `subtree_index` | `[]SubtreeContract` | opt | unchanged |
| `unmet` | `[]Term` | opt | filled by Go, never by the agent |
| `spent` | `Spent` | opt | `{tokens, leaves}`; filled by Go |

The values stay upper-case because the JSON Schema handed to models (`wire.SchemaFor[Handback]`) already uses them.

**`Check`** — one harness-run check and its verdict. Replaces `wire.VerifyResult`, `contract.TermRecord`,
`waves.stepResult`, `inspect.GateResult`, `LeafState.Verdict`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `name` | `string` | req | a `Term`, `verify`, `gate`, `land-test` |
| `verdict` | `Verdict` | req | `pass`, `fail`, `not_run` |
| `reason` | `string` | opt | required with `not_run`: `remote_workdir`, `shape`, `child_result_unread`, `skipped` |
| `command` | `string` | opt | |
| `exit` | `int` | opt | -1 when it could not start |
| `ms` | `int64` | opt | |
| `evidence` | `string` | opt | an exit code, sha, job id or path; never prose |
| `by` | `Actor` | req | `owner`, `dispatch` (the judged tests verdict only), `land` |
| `at` | `time.Time` | req | |

### 1.6 Dispatch, hop, envelope, event

**`Dispatch`** (`agent.Record`, file `dispatch-record` v2) — one attempt: one process, one record.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 2 |
| `id` | `DispatchID` | req | |
| `trace` | `Trace` | req | replaces `parent`, `depth` (derived from the chain), `task_id`, `batch_id`, `plan_task`, `retry_of`, `takeover_of` |
| `time` | `time.Time` | req | start |
| `status` | `DispatchStatus` | req | |
| `error` | `*Error` | opt | replaces the `error` string; `kind` is typed |
| `fail_kind` | `FailKind` | opt | `availability`, `quality`, `policy`, `canceled` |
| `budget` | `Budget` | opt | replaces `budget_kind` and `cutoff` |
| `partial` | `bool` | opt | answer text was kept from a failed run (replaces status `partial`) |
| `request` | `agentconfig.Overlay` | req | what was asked (replaces the route keys of `RunOptions`, `route`, `overlay`, `fallback_mode`) |
| `plan` | `*RoutePlan` | opt | the routing decision |
| `route` | `route.Resolved` | opt | the route that answered; replaces `agent`, `ran_as`, `ran_route`, `model`, `invoked_model`, `runner`, `billing_key`, `type` (derived from model) |
| `reported_model` | `string` | opt | the id the vendor stream named |
| `launch` | `*Launch` | opt | what the child was given: `{env_names []string, capabilities []string, config_files []string}` — names and paths only, never values |
| `serve` | `*ServeSession` | opt | set when `route.runner` is `serve` (§8.4) |
| `hops` | `[]Hop` | opt | every route tried, in order (today `attempts`) |
| `role` | `Role` | opt | `owner`, `fleet` |
| `caps` | `Caps` | opt | `{max_depth, max_children, max_tree_tokens *int}` |
| process | — | opt | `pid`, `ppid`, `pgid`, `pid_start`, `owner`, `launcher`, `host`, `background`, `live`, `cwd`, `tree`, `log`: unchanged |
| progress | — | opt | `activity`, `tool_stats`, `progress`, `first_event_ms`, `duration_ms`, `session_id`, `usage`, `proxy`: unchanged |
| writes | — | opt | `wrote`, `tree_changed`, `predirty_touched`, `changed`, `stopped_at`, `report`: unchanged |
| `cancel` | `*CancelInfo` | opt | unchanged machine, respelled phases |
| `resend` | `*Resend` | opt | today `resumer *Claim`; renamed so `Claim` means one thing (§1.9) |
| `preflight`, `experiment`, `jev`, `jev_pairs` | — | opt | unchanged |

**`Hop`** — one route tried inside a dispatch.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `route` | `route.Resolved` | req | |
| `reported_model` | `string` | opt | |
| `not_started` | `bool` | opt | refused before start |
| `errors` | `[]Error` | opt | every try's failure, oldest first |
| `codemode` | `string` | opt | `off`, `on`, `only` |
| `codemode_reason` | `string` | opt | |

**`Envelope`** (`ask-envelope` v2, wire only) — the body `dispatch --format json` prints and the `result` event
carries. v1 has about 40 fields; v2 groups them.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 2 |
| `trace` | `Trace` | req | replaces `dispatch_id`, `task_id`, `batch_id` |
| `status` | `DispatchStatus` | req | |
| `error` | `*Error` | opt | null on success |
| `budget` | `Budget` | opt | |
| `partial` | `bool` | opt | |
| `route` | `*route.Resolved` | opt | answered; replaces `agent`, `provider` (which held the profile), `model`, `runner`, `type`, `route`, `context_window` |
| `requested` | `*agentconfig.Overlay` | opt | set when another route answered; replaces `invoked_model`, `requested`, `requested_route` |
| `fallback` | `*Fallback` | opt | `{from Resolved, reason string, kind ErrorKind}`; replaces `fallback_from`, `fallback_reason`, `fallback_kind`, `requested_why` |
| `hops` | `[]Hop` | opt | |
| `answer` | `string` | req | |
| `structured` | `json.RawMessage` | opt | |
| `handback` | `*Handback` | opt | |
| `verify` | `*Check` | opt | |
| `usage` | `*Usage` | opt | unchanged shape |
| `transport` | `*Transport` | opt | unchanged shape |
| `duration_ms`, `turns`, `session_id` | — | opt | unchanged |
| `denials`, `dropped`, `schema_unchecked`, `emulated`, `handoff` | — | opt | unchanged |
| `stopped_at`, `lane`, `changed` | — | opt | unchanged (a budget end) |
| `ran_on` | `string` | opt | rendering of `route.Label()`; kept for one version |

**`Event`** (`dispatch-events` log) — unchanged shape; `dispatch_id` and `via` become a `trace`; `type` becomes
`EventType` (`start`, `text`, `tool_use`, `tool_result`, `retry`, `progress`, `usage`, `result`, `error`,
`takeover`, `thinking`); a `result` event's `status` is a `DispatchStatus`.

### 1.7 Contract (`I/platform/contract`, `contract` v+1)

Kept whole (owner-named); it gains `trace`, uses the shared types, and its `Stage` type is renamed `TermWhen` because
"stage" now names a graph level.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema`, `term_policy` | `int` | req / opt | unchanged |
| `id` | `ContractID` | req | |
| `trace` | `Trace` | req | replaces `scope.plan`, `scope.plan_task`, `scope.lane` |
| `parent`, `children` | `ContractID`, `[]ContractID` | opt | |
| `scope` | `Scope` | req | `{unit string, kind ContractKind, own []string, verify, report string}` |
| `owner` | `Party` | req | `{role Role, route route.Resolved, tier string}` |
| `terms` | `[]Term` | req | fixed at open |
| `limits` | `Limits` | req | `{depth, tokens, leaves int}` |
| `records` | `[]Check` | opt | replaces `[]TermRecord` |
| `handback`, `result` | `*Handback` | opt | one type for both |
| `holders` | `[]DispatchID` | req | |
| `failed` | `FailReason` | opt | `limit`, `term`, `owner-dead`, `canceled`, `deadline`, `unreadable` |
| `executed_tests` | `bool` | opt | |
| `state` | `ContractState` | req | `opened`, `working`, `verified`, `closed`, `failed` |

`ContractKind`: `function`, `test-repair`, `file`, `task`. `Role`: `owner` (depth 1, may sub-contract), `fleet`
(depth 2, never sub-contracts). `Term`: `lane`, `proxy` (open); `leaves` (during); `gate`, `tests`, `handback`,
`report` (return); `tick`, `proxy-closed`, `landed` (close). `TermWhen`: `open`, `during`, `return`, `close`.

### 1.8 Review (`I/dev/review/loop`, `ask-review` v+1)

A review is a stage; its ledger is the stage's detail record.

**`Review`** (today `reviewFile`): `schema int`; `id RunID` (a standalone review is a run of kind `review`);
`trace Trace` (through `stage`); `head`, `base`, `repo`, `tree`, `reviewed`, `reviewed_tree` strings (unchanged);
`lane_base bool`; `dirty []string`; `bar Severity` (today `fixBar`); `cap int`; `rounds []ReviewRound`;
`settled []Finding`; `stages []stageTime`; `updated time.Time`.

**`ReviewRound`**: `n int` req; `phase ReviewPhase` opt (`other` — other-family reviewers, the default; `self`;
`final` — the one round after fixes); `reviewers []ReviewerRun` req; `findings []Finding` req;
`suppressed []SuppressedFinding` opt; `verdict ReviewVerdict` req (new: stored, not recomputed);
`reviewed_sha`, `reviewed_patch_id` opt.

**`ReviewerRun`**: `step StepKey` req; `dispatch DispatchID` opt (new: links the reviewer to its attempt);
`route route.Resolved` req (replaces `agent`, `model`); `status ReviewerStatus` req — `judged` (returned a verdict
that parsed), `not_run` (failed or came back unjudged twice); `shard string` opt; `retried`, `same_family`,
`partial bool` opt.

**`Finding`**: `id FindingKey` req; `severity Severity` req (`LOW`, `MEDIUM`, `HIGH`, `CRITICAL`; never edited);
`file string`, `line int`, `claim string` req; `resolution Resolution` req — `open` (replaces the empty string),
`fix` (will be or was fixed), `contest` (refuted with a `cite`), `escalate` (sent to the owner), `techdebt` (filed),
`dropped` (R39); `cite`, `cite_text`, `reason` opt; `fix_span *{file, start, end}` opt; `reopened bool` opt.

`ReviewVerdict`: `SHIP`, `FIX REQUIRED`, `BLOCK`, `unjudged`. A round whose every reviewer is `not_run` is
`unjudged`; `SHIP` needs at least one `judged` reviewer and no open finding at or above `bar`.

`lanes/review.Verdict` (git ref `refs/lanes-review/<patch>`): `patch_id`, `verdict ReviewVerdict` (replaces
`clean bool`), `round`, `reviewers []StepKey` (judged ones only), `findings_open *int`, `recorded_at`, `commit_oid`,
`review RunID` (new back-reference).

### 1.9 Gates, lanes, land queue, coordination

**`Gate`** — one owner decision that holds only the orders it names. Authored in the plan's `## Decisions`
section; replaces the `ownerGate` title regex and the template's "an open one keeps the plan waiting". Holding only
named orders loosens today's whole-plan wait (R40-compatible).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `key` | `GateKey` | req | |
| `question` | `string` | req | |
| `options` | `[]Option` | req | `{letter string, text string}` |
| `recommended` | `string` | opt | a letter |
| `blocks` | `[]OrderKey` | req | |
| `status` | `GateStatus` | req | `open`, `answered`, `dropped` (struck; its orders no longer wait) |
| `answer` | `string` | opt | a letter or free text; required with `answered` |
| `answered_at` | `time.Time` | opt | |
| `answered_by` | `string` | opt | `owner`, or `recommended` when the standing auto-approve rule applied |

**`Lane`** (`lane.json`, gains `schema`): `schema int`; `name LaneName`; `trace Trace` (through `order`; new);
`path`, `branch`, `base`, `target string`; `session string`; `route *route.Resolved` opt (replaces `agent`);
`port int`; `owns []string`; `role LaneRole` (`work`, `collector`); `parents []LaneName` (mirror of the parent ref);
`status LaneStatus`; `created_at time.Time`.

`LaneStatus`: `open` (worktree exists, being edited), `ready` (`lane.ready` written: gate and review clean),
`queued` (a queue ref exists), `landing` (picked into a train rung), `landed`, `ejected`, `removed`. The refs stay
the source of truth for `queued`…`ejected`; `status` in `lane.json` is written by the same verb that moves the ref.

**`LandItem`** (`train.QueueItem`): `ref QueueRef`, `lane LaneName`, `tip_oid`, `base_oid string`,
`parents []LaneName`, `parent_tips map[LaneName]string`, `queued_at time.Time` (today `int64`).

**`LandOutcome`** (`train.Outcome` and `refs.EjectionReceipt`, one type): `lane`, `tip_oid`, `before_oid`,
`after_oid`; `result LandResult` — `landed`, `ejected`; `reason EjectReason` — `conflict`, `gate_failed`,
`review_blocked`, `new_tests` (R41), `error` (replaces the three bools); `detail string`; `resolver_dir string`;
`timing *Timing`; `trace Trace`.

**`Message`** (`msg-log` v2; also the shape of a session `Notice`): `schema int`; `seq int64`; `at time.Time`;
`from string`; `to string` opt (a member, or empty for the chat); `type MessageType`; `trace *Trace` opt;
`re MessageID` opt (the message this answers); `text string`; `files []MsgFile`.

`MessageType`: `note` (free text; every v1 message), `status` (progress on `trace`), `done` (a step ended; `trace`
has order and dispatch), `question` (the sender waits on an answer; pairs with `NEEDS_CONTEXT`), `answer`,
`escalation` (needs the owner), `overlap` (R33: a peer holds a path), `failure` (a `Failure` was filed). No
`heartbeat`: `Dispatch.activity` already carries last-signal time. Delivery stays the per-member cursor file
(`members/<member>.seq`), advanced after delivery — the same two-phase effect as Unread/MarkRead with no second file.

**`Claim`** (`claims` v2) — a statement of who is working on what; reported, never refused (R38). One type for
file claims (`worktree.Claim`), plan-task claims (the `<!-- working: … -->` comment, `docs.ClaimPlanTask`) and
in-flight claims (`inflight.TryClaim`).

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 2 |
| `kind` | `ClaimKind` | req | `file` (subject is a path), `order` (subject is an `OrderID`), `lane` |
| `subject` | `string` | req | |
| `holder` | `string` | req | session id |
| `agent_id` | `string` | opt | the subagent id or `DispatchID` behind it |
| `trace` | `*Trace` | opt | |
| `at` | `time.Time` | req | |
| `owner_start` | `string` | opt | process start token (unchanged) |
| `released` | `bool` | opt | a later line with the same kind, subject and holder releases it |

**`Ask`** (`asks` v2) — one owner prompt a session must act on: `schema`, `at time.Time`, `session`, `id AskID`,
`text`, `status AskStatus` (`open`, `closed` — replaces `done`).

**`Failure`** (`failures` log; gains registration): `schema int` (today key `v`), `id`, `kind FailureKind` (`audit`,
`lane_gate`, `plan_verify`, `bench`, `dispatch`, `contract`, `proxy_down`, `proxy_5xx`, `hook_p95`,
`overlay_unknown_key` — A2's list, unchanged), `subject`, `summary`, `log`, `at`, `seq`, `repo`, `trace *Trace`,
`job DispatchID` opt, `state WorkStatus` (replaces `queued|running|done|landed|failed`).

### 1.10 Status and reason enums (the one vocabulary per kind)

| Enum | Applies to | Values |
| --- | --- | --- |
| `WorkStatus` | run, order, stage, step, failure job | `pending` (defined, dependencies not yet passed), `ready` (derived: every dependency passed, no gate or hold; never logged), `blocked` (an open gate, a `hold`, or a claim the owner chose to wait on), `running` (a dispatch is in flight or the owner is working it), `passed` (judged good), `failed` (judged not good; a repair or retry may follow), `stopped` (ended cleanly without a verdict: rounds spent, churn, handover, budget), `skipped` (never started because a dependency failed), `canceled` (stopped on request) |
| `DispatchStatus` | dispatch, hop result, envelope, event, tree row | `running`, `ok` (ran to its end and answered), `failed` (see `error.kind`, `budget`), `canceled`, `lost` (the process is gone and left no terminal record) |
| `ErrorKind` | `Error.kind` | `auth`, `rate_limit`, `transient`, `fatal`, `quota`, `timeout`, `canceled`, `usage`, `schema`, `context` (today folded into `fatal` on the wire; `retry.KindContext`) |
| `Budget` | dispatch end | `deadline`, `stall` (cut off silent before any output; today only a `cutoff` value), `idle` (silent after output), `output`, `context`, `tokens`, `cost`, `contract` |
| `FailKind` | what a failed dispatch blames | `availability`, `quality`, `policy`, `canceled` |
| `Verdict` | every harness check | `pass`, `fail`, `not_run` |
| `HandbackStatus` | the agent's own report | `DONE`, `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`, `BLOCKED` |
| `ReviewerStatus` | one reviewer in one round | `judged`, `not_run` |
| `ReviewVerdict` | a round, a lane's review ref | `SHIP`, `FIX REQUIRED`, `BLOCK`, `unjudged` |
| `Resolution` | a finding | `open`, `fix`, `contest`, `escalate`, `techdebt`, `dropped` |
| `Severity` | a finding, the fix bar | `LOW`, `MEDIUM`, `HIGH`, `CRITICAL` (`I/platform/severity`) |
| `ContractState` | a contract | `opened`, `working`, `verified`, `closed`, `failed` |
| `GateStatus` | a decision | `open`, `answered`, `dropped` |
| `LaneStatus` | a lane | `open`, `ready`, `removed` |
| `LandStatus` | a `LandItem` (one queued tip) | `queued`, `landing`, `landed`, `ejected` |
| `Disposition` | a delivered completion | `accepted`, `stale`, `duplicate`, `invalid` |
| `LeaseStatus`, `ServeStatus` | an opencode server session, a server slot | §8.4 |
| `AskStatus` | an owner prompt | `open`, `closed` |
| `CancelPhase` | a dispatch's cancel machine | `canceling`, `signaled`, `canceled` |
| `ResendPhase` | a dispatch's re-send machine | `claimed`, `launching`, `adopted` (today `ClaimPhase`) |
| `BriefRole` | a brief | `implementer`, `researcher`, `plan-reviewer`, `lane-leaf`, `sub-orchestrator` |

Spelling: `canceled` (one l) everywhere, matching `context.Canceled` and the envelope's existing error kind.

## 2. Carrier table

| Artifact | Path pattern | Format | Why that format | Single writer | Readers | Version key |
| --- | --- | --- | --- | --- | --- | --- |
| Plan | `plans/<repo>/YYYY-MM-DD-<slug>.md` (resolved via the single `PLANS_DIR` / `PLAN_DRAFTS_DIR` resolver; see `2026-12-04-rulings.md`) | Markdown + YAML frontmatter + one YAML block per task | a person and a model author it and read it; prose and typed fields sit together | the author; `plan task` for the box, sha and strike marks | `plans.Parse`, `agents dispatch --waves`, `plan ready`, people | frontmatter `schema` (`plan`, new registration) |
| Order file | any `*.order.yaml` (or `.json`) passed to `agents dispatch` | YAML (JSON accepted: same struct) | authored by hand or by a model; comments allowed | the author | `ask.DecodeFile` (strict) | top-level `schema` (`order-file`, new) |
| Run definition | `state/harness/runs/<RunID>/run.json` | JSON | machine-written, read whole | the run's owning session (`agents dispatch`, `plan` verbs), temp file + rename | scheduler, `agents tree`, `plan status` | `schema` (`run`, new; replaces unregistered waves `state.json`) |
| Run log | `state/harness/runs/<RunID>/log.jsonl` | JSONL | append-only history; a checkpoint per transition | the run's owning session (its verbs and hooks) | fold into status; audits | `schema` per line (`run-log`, new) |
| Run status | `state/harness/runs/<RunID>/status.json` | JSON | rebuildable fold of the log for cheap reads | the fold (same session) | status line, `plan ready`, `agents tree` | `schema` (`run-status`, kind Cache) |
| Dispatch record | `state/harness/dispatch/<DispatchID>.json` | JSON | one mutable document per attempt | the dispatch process; the reaper only for `lost` and cancel phases | `agents status|result|wait|tree`, routing fit | `schema` 2 (`dispatch-record`) |
| Dispatch events | `state/harness/dispatch/<DispatchID>.events.jsonl` | JSONL | stream | the dispatch process | `agents result -f`, takeover | `schema` (`dispatch-events`) |
| Dispatch log | `state/harness/dispatch/<DispatchID>.log` | text | raw stdout+stderr | the dispatch process | people | none (opaque) |
| Envelope | stdout of `dispatch --format json`; `result` event | JSON | wire | the dispatch process | callers | `schema` 2 (`ask-envelope`) |
| Contract | `state/harness/contract/<ContractID>.json` | JSON | one mutable document with guarded transitions | the transition functions, called by the owner's dispatch and by the launching session at close | `agents contract`, reap | `schema` +1 (`contract`) |
| Review ledger | `state/harness/ask/reviews/<RunID>.json` | JSON | resumable round state | `review loop` | lane gate, land, reports | `schema` +1 (`ask-review`) |
| Review verdict | git ref `refs/lanes-review/<patch>` | JSON blob in a ref | keyed by patch id, travels with the repo's refs | `review loop` | `worktree land` | `schema` in the blob (new) |
| Lane | `<git dir>/lane.json` | JSON | per-worktree metadata | `worktree create|land|clean` | hooks, `worktree list`, overlap check | `schema` (`lane`, new) |
| Land queue | git refs `refs/land-queue/<target>/<ns>-<lane>`, `refs/lanes/<lane>/{parent,landed,ejected,…}` | git refs | atomic multi-ref compare-and-swap with no lock file; moving it to JSON would need a new lock (R40) | `worktree land` (enqueue), the drainer (land, eject) | train, hooks `lane-land-queue` | `schema` in the ejection and landed blobs (new) |
| Messages | `state/harness/msgs/<chat>/log.jsonl` | JSONL | append-only chat | `agents msg` (appends hold the existing per-chat sequence) | members via cursor files | `schema` 2 (`msg-log`) |
| Notices | `state/harness/worktree/…/<session>.jsonl` | JSONL | per-session inbox | the notifier verbs | the session's hooks | `schema` 2 (`notices`), shape = `Message` |
| Claims | `<claims dir>/<owner pid>-<session>.jsonl` | JSONL | one file per writer, so no interleaving | that session's hooks | claim check, `agents tree --files` | `schema` 2 (`claims`) |
| Asks | `state/harness/worktree/asks/<session>.jsonl` | JSONL | append-only per session | that session's hooks | Stop hook | `schema` 2 (`asks`) |
| Failures | `state/harness/notices/failures/failures.jsonl` | JSONL | append-only | `worktree` failure verbs | autofix, status line | `schema` (today `v`; `failures`, new registration) |
| Brief | rendered to the child's prompt | Markdown + YAML frontmatter | the model reads it; Go reads the same header back | `brief.tmpl` render | the child; four Go readers | frontmatter `schema` (`brief`, kind Wire) |
| Worktree ledger | `memory/worktrees/<date>-<lane>.md` | Markdown + frontmatter | read by people; lives in the memory bank (A1 owns it) | `worktree land` | memory search | frontmatter `schema` |

No sqlite store is proposed for this area: every read above is by id or a small directory scan (D9).

Registration: `run`, `run-log`, `run-status`, `plan`, `order-file`, `lane`, `failures`, `brief` are new rows in
`I/platform/schemas`; the waves `state.json` row is never added because `run.json` replaces it. Old `waves/…/state.json`
files are read once into a run of kind `plan` and left in place.

## 3. DAG

### 3.1 Node and edge types

```mermaid
flowchart TD
  Plan[Plan .md<br/>PlanID] -->|defines| Order
  Plan -->|declares| Gate[Gate<br/>GateKey]
  Run[Run<br/>RunID] -->|contains| Order[Order<br/>OrderKey]
  Order -->|sequence| Stage[Stage<br/>StageKey]
  Stage -->|round n has| Step[Step<br/>round.StepKey]
  Step -->|attempt k| Dispatch[Dispatch<br/>DispatchID]
  Dispatch -->|tries| Hop[Hop<br/>route.Resolved]
  Dispatch -->|holds| Contract[Contract<br/>ContractID]
  Dispatch -->|parent| Dispatch
  Dispatch -->|ends with| Completion[Completion<br/>Handback + Check]
  Order -->|blocked_by| Order
  Order -->|overlap| Order
  Order -->|indirect| Order
  Gate -->|gate| Order
  Stage -->|repair on failed| Stage
  Order -->|runs in| Lane[Lane<br/>LaneName]
  Lane -->|stacked| Lane
  Lane -->|collect| Collector[Collector lane]
  Lane -->|queued as| LandItem[LandItem<br/>QueueRef]
  LandItem -->|ends as| LandOutcome
  Stage -->|review detail| Review[Review ledger]
  Review -->|round| Finding[Finding<br/>FindingKey]
  Completion -->|logged as| Transition[Transition<br/>log.jsonl]
```

| Edge | From → to | Typed as | Source | Effect on scheduling |
| --- | --- | --- | --- | --- |
| contains | Run → Order | `Run.orders` | plan or order file | none |
| sequence | Stage → next Stage | `Edge{kind: sequence}` | flow | next stage starts when the previous is `passed` |
| repair | Stage → repair Stage | `Edge{kind: repair}` | `on_fail` | taken on `failed` while rounds remain |
| round / attempt | Stage → Step → Dispatch | `Trace.round`, `Trace.attempt` | runtime | none |
| blocked_by | Order → Order | `Edge{kind: blocked_by}` | `after:` | `to` is `pending` until `from` is `passed`; `skipped` if `from` fails |
| gate | Gate → Order | `Edge{kind: gate}` | `gates:` and the gate's `blocks:` | `to` is `blocked` until the gate is `answered` or `dropped` |
| overlap | Order → Order | `Edge{kind: overlap}` | computed from `owns` (union-find) | same group; run in declaration order |
| indirect | Order → Order | `Edge{kind: indirect}` | codegraph one-hop | later wave; lanes stay separate |
| stacked | Lane → Lane | `Edge{kind: stacked}` + `refs/lanes/<lane>/parent` | lane creation | child lands after parent |
| collect | Lane → Collector | `Edge{kind: collect}` | `phase` | one review on the collector's combined diff |
| parent | Dispatch → Dispatch | `Trace.parent` | runtime | caps (depth, children, tree tokens) |

Waves are `Run.waves`: the Kahn levels of the order graph over `blocked_by`, `overlap` and `indirect` edges. Fan-in
is in declaration order (`Stage.steps` order), which the runner already keeps.

### 3.2 Worked example

Plan `2026-12-04-schema-orchestration`, order `2.1` "Add route.Resolved", flow `code`: `execute` on codex, `test` on
claude, `review` fanned out to gemini and copilot with a repair loop back to codex. Profile and model names are
illustrative.

Routes after resolution (each a `route.Resolved`):

| Stage / step | agent | provider | profile | model | effort | wire | runner |
| --- | --- | --- | --- | --- | --- | --- | --- |
| execute / main | codex | openai | acct-a | gpt-codex | high | responses | cli |
| test / main | claude | databricks | ws-1 | claude-sonnet | medium | anthropic | pi |
| review / gemini | gemini | google | acct-g | gemini-pro | high | gemini | cli |
| review / copilot | copilot | github | acct-h | gpt-main | medium | openai | cli |
| repair / main | codex | openai | acct-a | gpt-codex | high | responses | cli |

`R` = `run-20261204T081500.000-3fa2c1`. Each row is one write.

| # | Writer | Record written | Id | Status change |
| --- | --- | --- | --- | --- |
| 1 | owner | `runs/R/run.json` (rev 1: order 2.1, stages execute, test, review, repair; edges sequence ×2, repair ×1) | `R` | run `pending` |
| 2 | owner | log seq 1–2 | `R`, `R/2.1` | run → `running`; order 2.1 → `running` (plan line shows `— IN_PROGRESS`) |
| 3 | owner | `lane.json` | `schema-orchestration-2.1` | lane `open` |
| 4 | owner | log seq 3–4 | `R/2.1/execute`, `R/2.1/execute/1.main` | stage → `running`; step → `running` |
| 5 | dispatch | `dispatch/20261204T081502.117-codex.json`, trace `{run R, order 2.1, stage execute, round 1, step main, attempt 1}`; contract of the same id | `20261204T081502.117-codex` | dispatch `running`; contract `opened` → `working` |
| 6 | dispatch | same record: `status failed`, `error.kind transient`, hop `#h1` | | dispatch → `failed`; contract → `failed` (`owner-dead` is not used: reason `term`) |
| 7 | owner | log seq 5 with `completion{dispatch …117-codex, attempt 1, status failed}` | `R/2.1/execute/1.main` | step stays `running` (an attempt failed; the step has not been judged) |
| 8 | dispatch | `dispatch/20261204T081640.502-codex.json`, attempt 2, `retry_of …117-codex` | `20261204T081640.502-codex` | dispatch `running` → `ok`; handback `DONE`, 2 changes; contract `working` → `verified` |
| 9 | owner | log seq 6–7, completion `{attempt 2, status ok, handback DONE, verify pass}` | step, stage | step → `passed`; stage execute → `passed` |
| 10 | owner | log seq 8–9 | `R/2.1/test`, `…/test/1.main` | stage → `running`; step → `running` |
| 11 | dispatch | `dispatch/20261204T082010.040-claude.json`, attempt 1 | | `running` → `ok`; handback `DONE`, `tests executed` |
| 12 | owner | log seq 10–11 | | step → `passed`; stage test → `passed` |
| 13 | owner | log seq 12–14; `ask/reviews/R.json` round 1 opened | `R/2.1/review`, `…/review/1.gemini`, `…/review/1.copilot` | stage → `running`; both steps → `running` |
| 14 | dispatch ×2 | `dispatch/20261204T082300.210-gemini.json`; `dispatch/20261204T082300.214-copilot.json` | | gemini `ok`; copilot `failed` (`rate_limit`) |
| 15 | dispatch | `dispatch/20261204T082431.900-copilot.json`, attempt 2 (the one reviewer retry) | | `failed` (`rate_limit`) |
| 16 | `review loop` | ledger round 1: reviewers `[{step gemini, status judged}, {step copilot, status not_run, retried true}]`; findings `[gemini-1-1 HIGH route.go:41 open]`; verdict `FIX REQUIRED` | finding `R/2.1/review#gemini-1-1` | — |
| 17 | owner | log seq 15–17: gemini completion `findings_open 1`; copilot completion `findings_open null` | | step 1.gemini → `failed`; step 1.copilot → `stopped` (`why: not_run`); stage review → `failed` |
| 18 | owner | log seq 18–19 (repair edge taken) | `R/2.1/repair`, `…/repair/1.main` | repair stage → `running`; step → `running` |
| 19 | dispatch | `dispatch/20261204T082700.008-codex.json`; ledger finding `gemini-1-1` resolution `fix`, `fix_span` set | | `ok`; handback `DONE` |
| 20 | owner | log seq 20–22 | | repair step → `passed`; repair stage → `passed`; stage review → `running` (round 2) |
| 21 | dispatch ×2 | `dispatch/20261204T083005.300-gemini.json`; `…083005.305-copilot.json` | steps `…/review/2.gemini`, `…/review/2.copilot` | both `ok` |
| 22 | `review loop` | ledger round 2 (`phase final`): both `judged`, findings `[]`, verdict `SHIP`; ref `refs/lanes-review/<patch>` `{verdict SHIP, reviewers [gemini, copilot], findings_open 0}` | | — |
| 23 | owner | log seq 23–25 | | both round-2 steps → `passed`; stage review → `passed` |
| 24 | `worktree land` | queue ref `refs/land-queue/main/<ns>-schema-orchestration-2.1`; `lane.json` | | lane `open` → `ready` → `queued` |
| 25 | drainer | `LandOutcome{result landed, after_oid 9c41e07…}`; `refs/lanes/schema-orchestration-2.1/landed` | | lane → `landing` → `landed` |
| 26 | owner (`plan task 2.1 --done --sha 9c41e07`) | log seq 26 `{order 2.1, to passed, sha 9c41e07}`; plan line `- [x] 2.1 — Add route.Resolved (9c41e07)`; contract `verified` → `closed` | | order 2.1 → `passed` |

Had both reviewers been `not_run` in round 1, step 16 would store verdict `unjudged`, step 17 would move the stage to
`stopped` (`why: unjudged`), no repair would run and the order would stay `running` for the owner: no path turns
"nobody reviewed" into a pass.

## 4. State machines

Actors: **owner** = the session that owns the run (the main session, or a sub-orchestrator for its own orders);
**dispatch** = the child process, for its own record only; **reaper** = the dead-process scan; **land** = `worktree
land` and the drainer; **person** = the human owner.

**`WorkStatus`** (run, order, stage, step)

| From | To | Who | When |
| --- | --- | --- | --- |
| `pending` | `ready` | derived | every `blocked_by` source is `passed`, no open gate, no hold |
| `pending` | `blocked` | owner | an open gate or a `hold` applies |
| `blocked` | `pending` | owner / person | the gate is answered or dropped; the hold is lifted |
| `pending`, `blocked` | `skipped` | owner | a `blocked_by` source ended `failed`, `stopped` or `canceled` |
| `ready` | `running` | owner | first dispatch launched, or the owner starts it inline |
| `running` | `passed` | owner | step: last attempt `ok`, hand-back `DONE` or `DONE_WITH_CONCERNS`, checks `pass`; stage: all steps passed (fan-out: the aggregate); order: last stage passed, lane landed, verify `pass` (R1: only after the owner read the hand-back) |
| `running` | `failed` | owner | a check `fail`, hand-back `BLOCKED`, open findings at or above the bar |
| `running` | `stopped` | owner | rounds spent, churn, `NEEDS_CONTEXT`, a budget end, an unjudged review |
| `failed` | `running` | owner | a repair round or a retry attempt starts |
| `stopped` | `running` | owner | `--retry`, an answer arrived, takeover |
| any non-terminal | `canceled` | owner / person | `agents cancel`, a strike in the plan (R2) |
| `passed` | `pending` | owner | reopen (`plan task --reopen`; today the `reopened <sha>` mark) |
| `skipped` | `pending` | owner | its failed dependency was reopened |

A run is `passed` when every order is `passed`, `skipped` or `canceled` and at least one passed; `failed` when one is
`failed` and nothing is running.

**`DispatchStatus`**

| From | To | Who |
| --- | --- | --- |
| (new) | `running` | dispatch, before the run starts (so a killed run stays visible) |
| `running` | `ok`, `failed` | dispatch |
| `running` | `canceled` | dispatch on its way out; reaper when the cancel machine reached `canceled` |
| `running` | `lost` | reaper (pid gone or reused, no terminal write) |
| `lost` | `ok`, `failed` | dispatch, if it was alive after all and writes its end |

**`ContractState`** (unchanged; `lifecycle.go`): `opened` → `working` (`Start`, dispatch) → `verified` (`Verify`,
Go on return) → `closed` (`Close`, owner session); any non-terminal → `failed` (`Fail`, Go or reaper); `working` →
`working` once by `Reassign`.

**`GateStatus`**: `open` → `answered` (person; or owner recording the recommended option under the standing
approval rule, `answered_by: recommended`); `open` → `dropped` (person or owner, struck with a cited reason, R2);
`answered` → `open` (person reopens). Agents never answer a gate.

**`LaneStatus`**: (new) → `open` (`worktree create`) → `ready` (owner: gate and review clean) → `queued` (`worktree
land`) → `landing` (drainer) → `landed` | `ejected` (drainer); `ejected` → `open` (owner resolves and re-queues);
`landed`, `open` → `removed` (`worktree clean`).

**`ReviewerStatus`**: set once per round by `review loop`: `judged`, or `not_run` after one retry. **`Resolution`**:
`open` → `fix` | `contest` | `escalate` | `techdebt` | `dropped` (owner session or the fixing leaf; `contest` needs
a `cite`); any → `open` with `reopened: true` (`review loop`, when a later round finds it again).

**`ReviewVerdict`**: computed by `review loop` per round; `unjudged` → another value only by a new round.

**`CancelPhase`** and **`ResendPhase`**: edges unchanged (`cancelEdges`, `claimEdges`); only the spellings change.

**`AskStatus`**: `open` → `closed` (the session's Stop hook or `asks close`). **`Claim`**: live → released (the
holder, or the claim check when the owner pid is dead).

## 5. Human-authored documents

### 5.1 Plan (`plans/<repo>/YYYY-MM-DD-<slug>.md`)

Markdown, because a plan is mostly argument (context, evidence tables, decisions) read by a person and a model.
YAML frontmatter for the few plan-wide typed keys. One fenced `yaml` block under each task line for that task's
typed fields, decoded with `KnownFields(true)` into `orch.Order` — the same struct an order file decodes into.

Why this split and not the alternatives:

| Option | Regexes left | Cost |
| --- | --- | --- |
| Today: one line, `—`-separated attributes | about 15 on the line (`plans.go:67-87`, `waves.go:67-72`, `ready.go:53-56`, `doc.go:128,160`, `tick.go:521-526`), two `Blocked by` parsers | every new field is a new regex; `owns:` must be last |
| All orders in frontmatter | 3 (box, key, sha) | about 7 lines × tasks above the Context; title duplicated |
| One `orders:` block under `## Tasks` | 3 | key written twice (block and checkbox); drift needs a lint |
| **Per-task block (recommended)** | 3 | 5–8 more lines per task; nested fence must survive `mdsmith fix` (Risks) |
| Sidecar `<plan>.orders.yaml` | 3 | two files per plan to move, archive and review |

Frontmatter keys:

| Key | Type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | int | req | plan format version (1) |
| `id` | `PlanID` | req | equals the file stem; `docs-plan` writes it when it dates the file |
| `title` | string | req | |
| `created` | date | req | |
| `snapshot` | string | req | commit the line numbers come from |
| `repo` | string | req | repo name (the plans folder name) |
| `flow` | string | opt | default flow for tasks; default `code` |
| `flows` | map of flow name to a list of `Stage` | opt | plan-local stage templates; built-ins come from one embedded file |
| `route` | Overlay | opt | route request every order derives from |
| `gate` | string | opt | the wave gate command (replaces "first bash fence under `## Phases`") |

Body sections (the four the hooks check stay): `# Plan:`, `## Context`, optional `## File map`, `## Interface`,
`## Phases`, `## Waves` (now a rendering of `Run.waves`, not an input), `## Leaf rules`, `## Risks`, `## Notes`,
`## Decisions`, `## Tasks`.

Task line grammar (the whole of it): `- [ ] <OrderKey> — <title>`, with the machine marks R1 and R2 already
define: `- [x] … (<sha>)`, `— IN_PROGRESS`, `~~…~~ — CANCELED: <why>`. `Phase 2.1` is accepted as the key on input.
The marks are a projection of the run log written by `plan task`; a box a person ticked by hand is imported as a
`passed` transition `by: person` at the next read (the pattern A1 uses for outside edits). The `<!-- working: -->`,
`<!-- lane … -->`, `<!-- partly landed: -->` and `<!-- reopened -->` comments stop being written: they are `Claim`,
`Order.lane`, a `Transition` and a reopen transition.

Task block keys: `owns` ([]string), `after` ([]OrderKey), `gates` ([]GateKey), `hold` (string), `flow` (string),
`route` (Overlay: `agent`, `provider`, `profile`, `model`, `effort`, `tier`, `runner`, …), `verify`, `findings`,
`brief` (string), `manual`, `inline` (bool). An unknown key or an `after` id that names no task is a decode error
naming the nearest valid one; prose goes in `hold`. That is one rule where today `waves.go` keeps prose and
`ready.go` gives up on the whole value.

Decision item (in `## Decisions`): the checkbox line `- [ ] D2 — <question>` followed by a block with `options`
(map letter → text), `recommended`, `blocks` ([]OrderKey), `answer`.

Example:

````markdown
---
schema: 1
id: 2026-12-04-schema-orchestration
title: Orchestration schema
created: 2026-12-04
snapshot: c2aa14027
repo: claude-code
flow: code
gate: rtk go build ./internal/... && go vet ./internal/platform/orch/...
---

# Plan: Orchestration schema

## Decisions

- [ ] D2 — Where do task attributes live?
  ```yaml
  options: {a: one line with attributes, b: a YAML block under the line}
  recommended: b
  blocks: ["2.2"]
  ```

## Tasks

- [x] 1.1 — Add the id types (4be0c1a)
  ```yaml
  owns: [internal/platform/orch/ids.go]
  route: {agent: claude, tier: standard}
  ```
- [ ] 2.1 — Add route.Resolved — IN_PROGRESS
  ```yaml
  owns: [internal/routing/route/route.go]
  after: ["1.1"]
  route: {agent: codex, effort: high}
  verify: go vet ./internal/routing/route/...
  ```
- [ ] 2.2 — Move the plan parser to the block decoder
  ```yaml
  owns: [internal/dev/plans/plans.go, waves.go, ready.go]
  after: ["2.1"]
  gates: [D2]
  ```
````

### 5.2 Order file (`*.order.yaml`)

YAML, because it is authored (comments, multi-line prompts) and it is pure data with no prose around it. Top-level
`schema`, then either one order (`key`, `title`, `owns`, `route`, `stages`, …) or `orders:` (a list, the noodle
shape). Strict decode; defaults come from the flow table only. The existing JSON pipeline files decode through the
same path, with `id` → `key`, `skill`/`builtin` → `kind` + `use`, `fanOut` → `steps`, `onFail.repair` → a sibling
stage, for one schema version.

### 5.3 Brief

Markdown with YAML frontmatter, rendered from `brief.tmpl`: the model reads the body, Go reads the header back. Keys:
`schema` (int), `trace` (Trace), `role` (BriefRole), `owns` ([]string), `mode` (`write`, `read-only`), `tier`
(`fast`, `standard`, `deep`, `frontier`), `fix` (bool), `verify`, `report` (string). Body: the task, then the leaf
rules. Replaces the `Agent:`, `Role:`, `Owned:`, `Mode:`, `Tier:`, `Fix:`, `Task:` header lines read by regex in
four packages. The route is not in the brief: it travels in the overlay, so a brief cannot name a route its dispatch
does not run on.

### 5.4 Hand-back

A JSON object matching the `Handback` schema: the typed `handback` tool call on a Pi run, else the last JSON object
of the answer (the rule `rules/overlay.md` already states for pipeline stages). JSON, because the model fills a
schema it is given. The `UNFIXED:` footer and the `ask: ran on` receipt stay as renderings (`Handback.Footer`,
`Resolved.Label`) and are never parsed back.

### 5.5 Agent definition (`agents/<name>.md`) and skill (`skills/<name>/SKILL.md`)

Unchanged carriers (Claude Code reads them natively, so unknown keys must be tolerated). Typed reading on our side:
agent frontmatter `agent`, `profile`, `model`, `effort` decode into an `Overlay` (the route request of that role);
`name`, `description`, `tools`, `maxTurns` stay as they are. A stage's `use:` names a skill by its frontmatter
`name`. Skill frontmatter belongs to the capability schema (parent plan §3).

## 6. Old → new mapping

### 6.1 Status spellings

| Where today | Old | New |
| --- | --- | --- |
| `agent.Record.Status`, `wire.Envelope.Status`, `wire.Result.Status` | `running` | `DispatchStatus running` |
| same | `ok` | `ok` |
| same | `error` | `failed` + `error.kind` |
| same | `partial` | `failed` + `partial: true` |
| same | `stalled` | `failed` + `budget: stall` or `idle` |
| same | `quota` | `failed` + `error.kind: quota` |
| derived (`record.go:150`, `record_read.go:196`) | `lost` | `lost` (stored by the reaper) |
| `Record.Cutoff` | `deadline`, `stall`, `idle`, `cancelled`, `auth-retry` | `budget: deadline|stall|idle`; status `canceled`; `error.kind: auth` |
| `waves.WaveState.Status` | `passed`, `failed`, `running`, literal `stopped` | `WorkStatus` same words (a wave is a derived group; its status is the fold of its orders) |
| `waves.LeafState.Status` | envelope status, `skipped`, `running` | step `WorkStatus`; the envelope status stays on the `Completion` |
| `waves.LeafState.Verdict` | `""`, `pending`, `ok`, `failed` | `Check.verdict`: absent, absent, `pass`, `fail` |
| `pipeline.Status` | `passed`, `failed`, `stopped` | `WorkStatus` same words |
| parent plan `Stage.Status` proposal | `pending`, `active`, `completed`, `failed`, `stopped` | `pending`, `running`, `passed`, `failed`, `stopped` |
| `contract.State` | `opened`, `working`, `verified`, `closed`, `failed` | unchanged |
| `contract.Verdict` | `pass`, `fail` | `Verdict` + `not_run` |
| `wire.VerifyResult.Reason` set | "not run (reason)" | `Verdict not_run` + `reason` |
| `inspect` term view | `pending` | no `Check` record yet |
| `contract.Status` / `wire.Handback.Status` | `DONE`, `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`, `BLOCKED` | `HandbackStatus`, unchanged |
| `reviewerRun.Status` | `completed` | `judged` |
| same | `not run` | `not_run` (rendered "not run") |
| `roundFinding.Resolution` | `""` | `open` |
| same | `fix`, `contest`, `escalate`, `techdebt`, `dropped` | unchanged |
| review verdict | `SHIP`, `FIX REQUIRED`, `BLOCK`, `unjudged` | unchanged; stored on the round |
| `lanes/review.Verdict.Clean` | `true` / `false` | `verdict: SHIP` / other |
| `Failure.State` | `queued`, `running`, `done`, `landed`, `failed` | `pending`, `running`, `passed`, `passed` + lane `landed`, `failed` |
| `CancelPhase` | `cancelling`, `signalled`, `cancelled` | `canceling`, `signaled`, `canceled` |
| `ClaimPhase` (re-send) | `claimed`, `launching`, `adopted` | `ResendPhase`, same values |
| tree subagent | `running`, `finished`, `error`, `stale` | `running`, `ok`, `failed`, `lost` |
| `agents wait` rows | `done`, `error`, `lost`, `timeout` | `ok`, `failed`, `lost`, `timeout` (`timeout` is the wait's own result, not a status) |
| `ask` run end (`contract.go:45-47`) | `finished`, `cancelled` | `ok`, `canceled` |
| `FailKind`, `contract.Reason`, envelope error kind | `cancelled` / `canceled` | `canceled` |
| envelope error kind | 9 values | `ErrorKind`, plus `context` |
| retry budget | `deadline`, `idle`, `output`, `context`, `tokens`, `cost`, `contract` | `Budget`, plus `stall` |
| `train.Outcome` / `EjectionReceipt` | `Landed`, `Conflict`, `GateFailed`, `ReviewBlocked` bools | `result` + `reason` |
| `Ask.Status` | `open`, `done` | `open`, `closed` |
| plan line | `[ ]`, `— IN_PROGRESS`, `[x] (sha)`, `[x] ~~…~~` | projections of order `pending`/`ready`/`blocked`, `running`, `passed`, `canceled` |
| contract kind, role, terms, tests, method, severity, tier, brief roles | as listed in A4 | unchanged values, named types |
| "Pipeline phases 1–10" (`plans.PipelinePhase`) | Review … Clean + push | unchanged; called **workflow phases** so "stage" means only a graph level and "phase" only a plan grouping |

### 6.2 Id formats

| Old | New |
| --- | --- |
| dispatch `20261204T070116.130-gemini` | `DispatchID`, unchanged |
| `batch-<stamp>-<6hex>`, `loop-…`, `review-…` | `RunID` `run-<stamp>-<6hex>` with `kind`; old prefixes still parse |
| finding `<reviewer>-<round>-<n>` | `FindingKey` unchanged; `FindingID` = `<StageID>#<key>` |
| contract id = owner's dispatch id | `ContractID`, unchanged |
| plan task `Phase N.M[a]`, `N.M[a]` | `OrderKey` `N.M[a]` (the word `Phase` is accepted on input, never stored) |
| `R3` | `OrderKey` unchanged |
| `D2` | `GateKey`; a decision is a gate, not an order |
| positional `#N` | input shorthand only; resolved to an `OrderKey` before storing |
| wave leaf `W.k` | `OrderKey`; the wave is `Run.waves`, computed |
| `<slug>-W.k` as task id | `OrderID` `<RunID>/<OrderKey>` |
| `<slug>-W.k` as lane name | `LaneName` `<plan slug>-<OrderKey>` from one function |
| plan lane `lane-<N.M>` | `GroupKey` (lowest `OrderKey` of the component) |
| partition task `1.k` / `2.j` | `OrderKey` in a run of kind `batch` |
| `refs/land-queue/<target>/<ns>-<lane>` | `QueueRef`, unchanged |
| plan = file path | `PlanID` (file stem, also in frontmatter) |
| wave state dir `<slug>-<hash8 of path>` | `state/harness/runs/<RunID>/` with `Run.plan` |
| fan-out member id (`pipeline.Dispatch.ID`) | `StepKey` |
| ask id 4 hex | `AskID` `<session>#<4hex>` |
| agent type `coworker` (`agentid.CoworkerType`, overlay `"agent":"coworker"`) | removed; no agent, runner or matrix cell replaces it (owner, 2026-12-04) |
| record `runner` empty / `pi` | `Runner` `cli`, `serve`, `sdk`, `http` or `pi`, always set (§8) |
| message `seq` | `MessageID` `<chat>#<seq>` |

Fields A4 lists as written and not consumed: `Pipeline.After` → `Order.after` (read by the scheduler);
`waves.State.Next` → dropped (the fold of the log says what is next); `PlanPartition.Held` → `Order.hold` and gate
edges; `PlanPartition.Hot` → `Run.groups`.

## 7. Open decisions

- [ ] D1 — Dispatch status: fold six values into five?
  a) fold to `running|ok|failed|canceled|lost`, with `error.kind`, `budget` and `partial` carrying the detail;
  envelope and record go to schema 2; v1 readers keep working through `Migrate`. b) keep `ok|error|partial|quota|
  stalled` and only add `canceled`, `lost`.
  Today: 6 stored values + 1 derived, and 5 `cutoff` values that overlap `budget_kind`.
  Recommended: a — one question ("did it end well") has one answer field; the reasons already have typed homes.
  Blocks: the envelope and record schema bump.
  Answer: —
- [ ] D2 — Task attributes carrier.
  a) keep the one-line form; b) a YAML block under each task line; c) one `orders:` block; d) frontmatter; e) a
  sidecar file. Counts in §5.1.
  Today: about 15 regexes and two `Blocked by` parsers.
  Recommended: b — one strict decoder, the title and the fields each written once, same struct as an order file.
  Blocks: the plan parser work and the template rewrite.
  Answer: —
- [ ] D3 — Success words: `passed` for judged work and `ok` for a finished attempt, or one word for both?
  a) two words (this draft); b) `completed` for both (the parent plan's `Stage.Status` proposal).
  Today: `ok`, `passed`, `finished`, `done`, `completed`.
  Recommended: a — a dispatch can end `ok` while its step is `failed` (hand-back `BLOCKED`, verify failed); two
  words keep those apart in one log line.
  Blocks: every enum in §1.10.
  Answer: —
- [ ] D4 — A dispatch launched outside any run (`agents dispatch -- "task"`).
  a) no run record; its trace root is its own `DispatchID` (`trace.root`); b) always create a run of kind
  `single` (3 more files per one-off dispatch).
  Recommended: a.
  Blocks: nothing.
  Answer: —
- [ ] D5 — Is the wave authored or computed?
  a) computed from the edges; the key's first number is a phase label only; b) keep `W.k` meaning wave W.
  Today: `waves.go:67` reads it as a wave, `partition_plan.go:53` says it is not.
  Recommended: a — an edit that adds a dependency then never renames a task.
  Blocks: the template text for `## Tasks` and `## Waves`.
  Answer: —
- [ ] D6 — Which side holds a task's done state?
  a) the run log is the record; the plan's box, sha, strike and `IN_PROGRESS` are projections `plan task` writes,
  and a hand-edited box is imported; b) the plan line stays the record and the run log mirrors it.
  Recommended: a — R1's marks stay visible where the owner reads them, and no status is parsed out of prose.
  Blocks: `plan tick`, `docs-plan`.
  Answer: —
- [ ] D7 — Package home for the shared types.
  a) new `I/platform/orch` (stdlib only; `dev/plans`, `lanes`, `agent`, `contract` can all import it); b) grow
  `I/agent/pipeline` (imports `agentconfig`, so `dev/plans` and `platform/contract` cannot import it).
  Recommended: a.
  Blocks: everything in §1.
  Answer: —
- [ ] D8 — Fold `Notice` into `Message`?
  a) one record shape in both logs (files stay where they are); b) leave `Notice{from, kind, text}`.
  Recommended: a.
  Blocks: `notices` schema 2.
  Answer: —
- [ ] D9 — A sqlite index over dispatch records and run logs?
  a) none: reads are by id or a scan of one directory; b) a derived index for `agents tree` and history queries.
  Today: `record_index.go` scans by stamp prefix.
  Recommended: a now; revisit with a measured `agents tree` time.
  Blocks: nothing.
  Answer: —
- [ ] D10 — Reviewer token: `not_run` stored and "not run" rendered, or keep the stored space?
  Recommended: `not_run` — it is then the same token as `Verdict not_run`; the ledger migration rewrites old rows.
  Blocks: `ask-review` schema bump.
  Answer: —
- [ ] D11 — `RestartScope` on the repair loop (`stage` | `step` | `rest`).
  a) add the field with default `stage` (today's behaviour); b) leave it out until a flow needs `step` or `rest`.
  Recommended: b — no current flow asks for it; the enum is recorded here so adding it later is not a redesign.
  Blocks: nothing.
  Answer: —

- [ ] D12 — Default execution mode (`Runner`) per kind of stage. Evidence and the full comparison: §8.
  Owner ruling this option list rests on (2026-12-04): the opencode server is the reusable execution layer for any
  served model; work is not routed around it by default.
  a) `serve` is the default for every stage kind on a served-model route with agent `opencode`: tool-less review,
  read-only research and code edit each run as a leased session, differing only in the session's tool permissions
  and `read_only`. claude and codex keep their current defaults (`pi` on Databricks, `cli` on own login); copilot
  stays `sdk`; `http` stays the typed `--tools=false` path. Every mode is recorded in `route.runner`.
  b) as a, and claude- and codex-asked stages on Databricks also move to `serve` once a count of leased-session
  runs exists (the same served models, one execution layer).
  c) today's behaviour, only recorded: tool-less opencode runs stay standalone; `serve` is tools-on V2 only.
  Today: c without the record. 51 of 137 opencode Databricks runs were tool-less reviews cut at 2m0s with no answer
  text kept; those were not leased sessions (`gatedServe` is reached for tools-on runs). 110 of 110 Pi-runner records
  are ok. No record says how many runs used a leased session.
  Recommended: a — it makes the server the one path for opencode work, so its sessions, plugin proof, hooks and
  commands are exercised by every stage kind, and it changes no cell that works today. It needs three things first,
  each already a task elsewhere: the reviewer time and kept-text fixes (opencode-pi-e2e 2.1, 2.2), `runner: serve`
  on the record so leased runs can be counted, and a tool-less session (permissions off) on the leased server, which
  does not exist yet. b waits on that count: moving claude and codex off a mode with no recorded failure needs
  evidence the server path matches it.
  Blocks: the flows' default `route.runner`; the `serve` fields on `Dispatch` (§8.4).
  Answer: —

References weighed and where each landed: noodle (strict decode, flow defaults in one place, scheduler writes the
definition and the owner writes status → `run.json` vs `log.jsonl`); Orca (run as namespace, task vs dispatch, both
ids on `worker_done` → `Completion`; its `dispatched`/`completed` map to `running`/`passed`; `heartbeat` left out);
EGM (owner never writes code; read-only reviewers; one retry then `not_run` → already in `reviewround.go`, now
typed); zenflow (`dependsOn` → `after`; per-step `timeout` and `retries` → the overlay's `timeout` and `routes`;
`maxConcurrency` and `condition` not adopted: a new cap is R40 and a stage runs when the previous one passed);
routex (restart scopes → D11; the sliding-window budget not adopted: `max_rounds` exists and a new threshold is
R40); Aetheris (checkpoint after each step → one `Transition` per change); crewai-go (fan-in in declaration order →
`Stage.steps` order, already kept by the runner).

## 8. Execution mode: how a dispatch is executed

Added at the main session's request. Source for the matrix and counts:
`plans/claude-code/2026-12-03-opencode-pi-e2e.md` (cells C1–C14; 2,022 dispatch records, 2026-12-02 to
2026-12-04T04:39Z). The owner's framing: vendor SDKs normally bill API tokens, so the harness drives vendor CLIs
against Databricks serving endpoints through the loopback proxy; other approaches over the same endpoints are to be
compared.

### 8.1 `Runner` type

`type Runner string` in `I/routing/route` (today untyped string constants, `settings.go:22-24`). It answers one
question: which program runs the model loop for this dispatch.

| Value | Meaning | In the code today |
| --- | --- | --- |
| `cli` | the vendor CLI in print mode: one process, prompt in, event stream out | claude `-p --output-format stream-json` (`I/driver/claude/claude.go:32,92`); codex `exec --json` (`I/driver/codex/codex.go:169,390`); opencode `run --format json` (`I/driver/opencode/opencode.go:276`); agy headless stream-json (`I/driver/gemini/gemini.go:383`). Recorded as an empty `runner` |
| `pi` | the Pi runner carries the asked agent's run on a Databricks route | `--mode json`, switched to `--mode rpc` for a held session (`I/driver/pi/live.go:78-91`); chosen by `planRunners` (`I/agent/routeplan.go:417-433`). Recorded as `runner: pi` |
| `serve` | a session on a long-lived agent server (`opencode serve`), leased per dispatch; the server holds config, plugins, hooks and commands; the run attaches to the session | exists for tools-on opencode V2 runs: `gatedServe` leases a proven session from the daemon's warm pair, else starts a cold gated server (`I/driver/opencode/pairserve.go:269-309`); the run is `opencode run --server <base> --session <sid>` (`serverArgv`, `sessionArgv`). Landed in `28a3f2884`, `5c7ef609d`, `6f8926772`. Recorded today as an empty `runner`, the same as `cli` |
| `sdk` | a vendor protocol library drives the vendor runtime over its own RPC | copilot only: `github.com/github/copilot-sdk/go` (`go.mod:8`, `I/driver/copilot/sdk/sdk.go`). Recorded today as an empty `runner`, the same as `cli` |
| `http` | one streamed request to the serving endpoint, no agent loop, no child process | exists: `OneShotHTTP` (`I/agent/httprunner.go:100`), taken when `--tools=false` is typed (`HTTPDirect`, `I/agent/ask/execute.go:108`, `run.go:760`) and `CanOneShotHTTP` holds. Recorded today as an empty `runner`, so no record can be counted as this mode |
| `go` | an in-process Go agent loop over the proxy with the capability tool set | does not exist. Nearest code: the proxy's own search tool loop (`I/proxy/server/websearch.go:49,715`), which runs one fixed tool server-side. Not added to the enum until built (D12 option c) |

Request values (overlay `runner`): `auto`, plus any of the above. `auto` resolves by stage kind (D12) and agent
default (`agentid.Routing(...).DefaultDatabricksRunner`).

Where it sits: `route.Resolved.runner` (§1.3), so it is on `Dispatch.route`, every `Hop.route`, `Envelope.route`,
`Completion.route` and `contract.Party.route`; `RoutePlan.runners` keeps the ordered candidates. A held-open session
is a separate fact (`Dispatch.live`), not a runner value: claude (`claudeLive`, `claude.go:795`), agy (`agyLive`,
`gemini.go:1052`) and Pi (`rpcArgv`) each hold their own binary open.

Protocol modes checked and not in use as a dispatch transport:

| Candidate | Found |
| --- | --- |
| claude stream-json control protocol | input and output stream-json are used (`claude.go:90-92`, live sessions); no `control_request` handling found by `git grep` |
| `codex app-server` JSON-RPC | not used; the only mention is a user-facing restart note (`I/driver/codex/render.go:294`) |
| `opencode serve` | in use (the `serve` value): a warm pair in the proxy daemon plus a cold per-run server; the turn itself is still sent by an `opencode run` process attached to the server, not by Go calling the server's prompt API |
| Copilot SDK | in use (the `sdk` value) |
| ACP (Agent Client Protocol) | no reference in `internal/` or `go.mod` |

### 8.2 Per value: cells, route needs, events, failure modes

| Runner | Matrix cells | Needs from the route | Hand-back and events | Failure modes in the records |
| --- | --- | --- | --- | --- |
| `cli` | C1, C3, C5, C8, C9, C11, C12; C14 (a relay around C1); the first leg of C4 | any provider the CLI can reach; `wire` is the CLI's own; the child sees the session token on a proxied launch or the real credential on a direct one (A3) | full vendor stream mapped to `Event` (`text`, `tool_use`, `tool_result`, `usage`); hand-back is the answer's trailing object or footer, no typed tool. opencode keeps only `text` parts (`stream.go:144-153`) | opencode on Databricks 73 ok of 137: 51 `stalled` (all `kimi-k3`, `Tools:false`, cut at 2m0s, 4,396–11,806 output tokens and no answer), 12 `error`, 1 `partial`; opencode own login 206 of 206 `quota`; guard plugin proof missed once; claude 37 of 38; codex 192 of 194 on Databricks, 441 of 446 own login |
| `serve` | C1 and C3 when tools are on and opencode is V2 (the matrix does not split C1 by server or standalone; the split is not countable from records because the mode is not recorded); the retry target of replan 7.x | a Databricks profile for the warm pair (one server serves every Databricks profile; `Allows` checks the caller's token set and fence, `lease.go:29-35`); `wire` is opencode's own provider config; the server holds a daemon-minted token for all profiles, and each session's shell env is overwritten with the caller's own values, with the server password, key and config blanked (`sessionVars`, `lease.go:313-322`) | the run's JSON stream (`text`, `reasoning`, `tool`/`tool_use`, `step_start`, `step_finish`, `error`; `stream.go:19-66`) plus the server's event stream followed per session (`followEvents`, `sessionEvent`, `lease.go:404-470`); hand-back is the answer's trailing object or footer; only `text` parts reach the answer today | from the replan's review of the pair (R1–R12): an unknown version ran as V1; one failed `GET /api/info` ended a server and every session on it; a config change flipped the whole pair; a lost event stream was not noticed; each leased work dir stayed loaded. `5c7ef609d` is titled as fixing version probe, supervision and session isolation; which of R1–R12 it closes was not re-verified here. Guard proof missed once (1 record). No count of leased-session runs exists |
| `pi` | C2, C7, C10; the takeover leg of C4 | a Databricks route only (`routeplan.go:423`); `wire` from `pickWire` (`anthropic`, `responses`, else chat); the child sees only the session token, by reference in `models.json`; no own login | RPC events to `agent_settled`; typed `handback` and `gate` tools, so the hand-back is a tool call, not parsed text | 0 of 110 not ok; one plan fell back to the CLI (`proxy did not become healthy within 3s`); 41 of 110 records have `route: null` (read `ran_route`); C2 has 0 records |
| `sdk` | none (copilot and gemini cells are out of that plan's scope) | GitHub provider and account; the SDK sets the token on the child itself (`sdk.go:65`) | SDK RPC events; permission callbacks (`sdk/permissions.go`) | not counted in that plan; unverified here |
| `http` | none: every cell's task writes a file. It covers the workload behind C1's 51 stalls (a tool-less diff review) | `wire` one of `anthropic`, `responses`, `openai` (`oneShotEndpoint`, `httprunner.go:86-97`); an auth method other than `cli`; no child exists, so the credential never leaves the harness process (`providers.Authorize`, `httprunner.go:235`) | `text` and `usage` events as deltas arrive, so a cut-off run keeps its partial text; no tool events, no session, no typed hand-back tool; an output schema is sent as a prompt instruction only (`oneShotBody`, `httprunner.go:155-157`); attachments are inlined; output capped at 16,000 tokens on the Anthropic wire | none countable: the record does not name the mode. Unverified: why the 51 `Tools:false` opencode reviews did not take this path (`execute.go:108` sets it only when the flag is typed on that command line), and whether these calls pass the loopback proxy's quota and usage accounting (the request is authorised in-process and sent to the provider's base URL) |
| `go` | would take Pi's cells (C2, C7, C10) | every wire the proxy translates; capabilities from the parent plan's §3 | whatever is built | none; it would replace the one mode with no failures |

Databricks-hosted alternatives (Responses API server-side tools, batch inference through `ai_query`, agent serving):
**unverified** — `git grep -il 'ai_query\|agent serving\|server-side tool'` over `rules/`, `docs/`, `skills/` and
`internal/` finds nothing, so nothing in this repo says whether the configured workspaces offer them. The code that
exists shows only that Responses-wire endpoints are called for single streamed turns (`oneShotEndpoint`).

### 8.3 opencode-pi-e2e tasks against this schema

| Task | Verdict | Why |
| --- | --- | --- |
| 2.3 dry-run `runners:` row | subsumed | every hop is a `route.Resolved` with `runner`; `--dry-run` prints the resolved routes (parent plan 1.3), so text and JSON carry the runner per hop with no separate `Runners []string` |
| 2.4 `gateway resolve coworker` mismatch | falls away | `coworker` is retired (owner, 2026-12-04); cell C13 goes with it. The general point stands: `gateway resolve` and dispatch share one request → `Resolved` function |
| 2.5 typed agent plus typed pool | separate | it is a pick rule (`tierRotationFilter`, `tierpool.go:461-466`) behind that plan's D3; the schema only makes the outcome visible in `Resolved.provider` |
| 3.1 probe per agent × runner | partly | the inventory of usable routes (parent plan 1.2) can list the (agent, runner, provider) cells to probe instead of a hand-built loop; the live probe itself stays, because a valid credential does not prove a run |

### 8.4 The opencode server as an execution mode

Owner, 2026-12-04: opencode is "a programmable agent server" — `opencode serve` with sessions, plugins, hooks,
commands and its own config, driven by our agents, gives SDK-like control without API-token billing; the goal is to
make it the reusable execution layer for any served model. What exists (all in `I/driver/opencode`, on main) and the
typed records it becomes:

| Type | Fields | Today |
| --- | --- | --- |
| `ServeSpec` — what a warm server serves; its `key` is the identity of a config | `key string` (digest of the rendered config); `bin string`; `config` (harness config minus providers, model and proof options); `carried []string` (env names carried to the server: `OPENCODE_*`, `XDG_*`, `HARNESS_OPENCODE_*`, minus credential and config) | `pairSpec` (`pairconfig.go:22-28`) |
| `ServeSlot` — one warm server | `tag string` (`lease-<…>`, the proxy path `/d/<tag>` that maps to the dispatch its lease serves); `base string`; `spec key`; `seats int`; `dirs []string` (loaded locations, at most 64); `status ServeStatus` | `slot`, `serveProc` (`lease.go:57-66`, `plugin.go:544`); pair size 2, health check every 30 s, respawn backoff 2 s doubling to 60 s (`lease.go:43-52`) |
| `ServeSession` — one leased session, the unit a dispatch attaches to | `id string` (`ses_[A-Za-z0-9]+`); `lease string`; `trace Trace` (the dispatch it serves); `slot tag`; `dir string`; `model {provider, id, profile}`; `warm bool` (false = cold per-run server); `holder {pid, start}`; `proof Check`; `status LeaseStatus` | `session`, `LeaseRequest`, `LeaseReply` (`lease.go:68-77`, `I/proxy/lease.go:18-34`) |
| `PluginProof` — evidence the guard plugin is loaded in this session | `path string`; `nonce string`; verdict as a `Check` (`pass`, `fail`, `not_run`) | `pluginProof` (`plugin.go:486-510`); per session: an empty `<sid>.ask` file the plugin answers with the session's nonce at `<sid>.proof` (`prove`, `lease.go:327-340`) |
| `ServeCommand` — a command the server exposes | `name string`; `template string`; `description string`; `subtask bool` | projected from `commands/*.md` frontmatter and body; commands that allow the Agent tool are skipped (`overlay.go:77-108`) |
| `ServeEvent` — one server or run event | `type ServeEventType`; `session string`; `part {text, tool, call_id, state{status, input, output}, reason, cost, tokens}`; `error {name, message}` | `openCodeEvent` (`stream.go:19-49`) |

`ServeStatus` (a slot): `down`, `spawning`, `up`, `retiring`. `LeaseStatus` (a session): `leased` (session created,
env set, proof passed), `released` (run ended, session kept), `dropped` (session deleted: `noPersist`, a failed run
or a cancelled context), `orphaned` (the holder process exited; the follower ended it). `ServeEventType`: `text`,
`reasoning`, `tool`, `tool_use`, `step_start`, `step_finish`, `error` from the run stream; from the server's own
stream the code names the session-scoped type string it receives (`sessionEvent`) and reacts to deletion — the full
list of server event types was not read and is unverified.

On the dispatch record: `Dispatch.serve *ServeSession` (opt, set when `route.runner` is `serve`), so a record says
which session, which slot, warm or cold, and whether the proof passed.

How a stage's capabilities and hooks reach the server (one rendered config per `ServeSpec`; the parent plan's
`vendorcfg` codec for opencode is the place this is built):

| What | Delivered as | Code |
| --- | --- | --- |
| Tool-call hooks (PreToolUse, PostToolUse) | the generated guard plugin; modules are `settings.SpecsFor("opencode", "plugin")`; `safety-scan` fails closed, the rest fail open with a note; `rtk-rewrite` rewrites the command | `plugin.go:357-386` |
| Run-level hooks (before, during, after) | run by the Go host around the run (`hookHost`); names from `SpecsFor(…, "hosted")` | `hooks.go:32-42,215-261` |
| Rules | config `instructions` (the portable core, minus `CLAUDE.md`) | `overlay.go:50-62` |
| Skills | config `skills.paths` | `overlay.go:65-75` |
| Commands | config `command` | `overlay.go:77-125` |
| MCP servers, agents, permissions, providers | V2 config keys built by `v2MCP`, `v2Agents`, `v2Permissions`, `v2Providers` | `v2.go:128-318` |
| The session's environment | `PUT /api/session/<id>/environment` with the caller's env; server password, key and config blanked | `lease.go:268-270,313-322` |
| The route | the session's `model {providerID, id}` at create; the profile must be in the caller's token set and fence | `lease.go:294-311,29-35` |

What makes it reliable, and what each rests on:

| Property | Mechanism | Evidence |
| --- | --- | --- |
| A run never uses an unguarded server | per-session nonce proof before the run attaches; the caller verifies it itself | `leaseGate` (`pairserve.go:289-292`) |
| A lease problem never fails the dispatch | any lease error falls to the cold gated server | `gatedServe` (`pairserve.go:299-309`) |
| A dead holder frees its seat | follower polls the holder pid and start token every 2 s | `holderPoll`, `watchSession` (`lease.go:54,368`) |
| A dead server is replaced | 30 s health check, respawn with backoff, idle retirement | `pairserve.go:100-166` |
| One session cannot read another's credential | per-session env overwrite; the pair's own token is minted by the daemon | `sessionVars`; `PoolDeps.Mint` (`lease.go:37-41`) |
| An explicit session id is honoured | it uses the cold server, never the pair | `leaseGate` (`pairserve.go:270-272`) |

Where each other mode is weaker or stronger than the server:

| Mode | Stronger than `serve` | Weaker than `serve` |
| --- | --- | --- |
| `cli` (standalone `opencode run`) | no daemon dependency; one process to reason about | cold start per run; plugin proof per run; no warm config; this is the path the 51 stalled reviews took |
| `pi` | 0 of 110 failures on record; typed `handback` and `gate` tools; RPC `agent_settled` as the success signal | a Node dependency with its own tool set; no plugins, commands, skills or MCP (`--no-mcp --no-skills …`, so a brief must stand alone); Databricks routes only |
| `sdk` (copilot) | typed RPC and permission callbacks from the vendor | one vendor; bills that vendor's account |
| `http` | no child and no agent loop; the credential stays in the harness process; text streams as it arrives | no tools, no session, no hooks, no commands; the schema is only a prompt instruction |
| `go` (not built) | would remove both external runtimes | everything the server already provides would be rebuilt |

Gaps between today's code and "the reusable execution layer for any served model", stated as facts:

- The turn is sent by an `opencode run` child attached to the server; Go does not call the server's prompt API.
  Driving sessions from daemon Go was considered and rejected in the replan (its Approaches section).
- Only Databricks profiles are served by the pair (`pairMenu`, `Allows`); other providers use the cold server.
- A tool-less run does not lease a session (`gatedServe` is "for a tools-on V2 run").
- The hand-back is parsed from answer text; there is no typed hand-back tool as on Pi. A plugin-registered tool is
  the natural home; whether opencode plugins can register tools was not checked — unverified.
- The record does not say a run was leased, so the server path has no success count.

## Differences from the Astra draft

The other model's draft (job `20261204T074938.997-codex`, model `databricks-gpt-6-astra`, status `done`) is at
`memory/reports/2026-12-04-research-20261204T074938.997-codex.md` (753 lines). It was read (lines 1–470 and 540–753;
its worked example, lines 471–539, only in part) and its code claims were spot-checked.

Folded in from it:

- **Completion acceptance.** Its `CompletionDisposition` (`accepted`, `stale`, `duplicate`, `invalid`) and the
  rule that a completion finishes a step only when its dispatch is the step's current attempt. Adopted: a
  `Transition` that carries a `completion` also carries `disposition`; only `accepted` changes a status. This is
  what stops a late result from a superseded attempt from winning.
- **Launch receipt.** Its `LaunchReceipt` (environment names only, capability ids, config artifacts). Adopted as
  `Dispatch.launch {env_names []string, capabilities []string, config_files []string}` — the record of what the
  child was actually given, which the parent plan's Phase 5 report compares against the computed set.
- **Lane and land are two kinds.** It separates `LaneStatus` from `LandStatus`. Adopted: `LaneStatus` is `open`,
  `ready`, `removed`; `LandStatus` (on `LandItem`) is `queued`, `landing`, `landed`, `ejected`. A lane re-queued
  after an ejection is a new `LandItem`, so one lane can show two land results. Where §1.9, §3.2 and §4 say a lane
  is `queued`, `landing`, `landed` or `ejected`, read that as the status of its current `LandItem`.
- **A schema does not isolate the environment.** `EnvSpec.Environ` still starts from the inherited environment and
  scrubs (`I/agent/env.go`); the types here record and compare, they do not confine. Added to Risks.
- **Inventory corrections it found, confirmed:** `claims` is registered with a schema (`I/hooks/wthook/claims.go:35`);
  `Failure` carries its version under key `v` and has no registration (`I/dev/worktree/failures.go:78`).

Disagreements:

| Topic | Astra draft | This document | Reasoning |
| --- | --- | --- | --- |
| Index scheme | UUID roots (`plan-<uuid>`, `run-<uuid>`, `repo-<uuid>`) and numeric slots `o0001/s0003/p0007`, tombstones for retired nodes | authored keys: `RunID/OrderKey/StageKey/round.StepKey` | both survive edits. Keys such as `2.1` already exist in every plan, commit (`worktree commit --task`) and conversation; slots would rewrite all of them and need an allocator and a repo registry that do not exist. A slot scheme is the fallback if the owner wants ids that say nothing about content |
| Dispatch id | `<TaskID>/aNNNN`, replacing `<stamp>-<agent>` | unchanged id plus `trace` | the id names three files, the contract and the argument of `agents wait|result|cancel`; a path id is about 90 characters. "Contains or references its parent" is met by reference |
| Task as its own level | `Step → Task (generation) → Dispatch`; a rerun is a new task generation | no extra level: `round` is in the `StepID`, a reopen is a logged transition, attempts are numbered | the owner's hierarchy has five levels; the generation's job (telling reruns apart) is done by round and attempt |
| Success words | `completed` for groups, tasks and attempts; `passed` for checks | `passed` for judged work, `ok` for an attempt that ran to its end | with one word, "attempt completed, task not completed" reads as a contradiction in a log line; D3 |
| Task status | Orca's `pending, ready, dispatched, completed, failed, blocked` plus `cancelled`, `skipped` | `running` instead of `dispatched`; `stopped` kept | an order worked inline by the owning session is running without any dispatch; `stopped` (ended cleanly with no verdict) is an existing `pipeline.Status` |
| Spelling | `cancelled` | `canceled` | the envelope error kind and `context.Canceled` already use one l; either is fine, one must win |
| Plan carrier | every order, stage, step and decision in frontmatter; the checkbox is a rendering and a hand tick means nothing | per-task YAML block under the task line; box, sha and strike stay as projections and a hand tick is imported | R1 and R2 name the plan marks; frontmatter for a 92-task plan is hundreds of lines above the Context. D2, D6 |
| Authored order files | none; only a compiled JSON export | `*.order.yaml`, same struct | `agents dispatch <file>` exists today and takes authored files |
| Run storage | a directory tree per order/stage/step/task/attempt; logs wrapped in `Artifact` JSON; a per-run sqlite index | `runs/<RunID>/{run.json,log.jsonl,status.json}`; dispatch files stay where they are; no sqlite | every `agents` verb finds a dispatch by id in one directory today; base64-wrapping logs loses `tail -f`; no query was shown that a directory scan cannot answer (D9) |
| Package | keep `I/agent/pipeline` | new `I/platform/orch` | `dev/plans` cannot import `agent` (`ready.go:26` says so) and `platform/contract` sits below it; the shared ids must be importable by both |
| Contract id | `<TaskID>/contract-NNNN` | unchanged (the owner's dispatch id) | its point that one id conflates contract and attempt lifetime is right for a re-assigned contract; `holders` already lists both dispatches, so the rename buys little |
| Finding and verdict words | `fixed`, `contested`, `escalated`, `deferred`; `ship`, `fix_required`, `block` | `fix`, `contest`, `escalate`, `techdebt`; `SHIP`, `FIX REQUIRED`, `BLOCK` | the current words are typed by people (`review … --contest <id>`) and printed to models; only the empty string needed a name (`open`) |
| Effort | adds `provider_default`, `not_applicable` | optional field, absent when no knob was sent | its own rule is "no sentinel values, absence is an optional field" |
| In-context work | `Runner: in_context` | `Order.inline: true`; no dispatch, so no runner | a runner describes how a dispatch executes; inline work has no dispatch record |
| Conditions | `ConditionKind`, `DependencyRequirement`, `FailurePolicy`, `MaxConcurrency` on orders | not added | no current flow branches; a concurrency field is a new cap (R40) even when it copies today's value |
| Review `Quorum` | a field, zero = all | not added | a new threshold; today every planned reviewer is reported |
| Migration | `ImportMapping` documents per source | `schemas.Migrate` steps and `Parse*` accepting old id forms | the registry already has a per-format migration hook |
| Decode-time availability | drops the parent plan's "unserved model fails at decode" as a new refusal | keeps it | it is the existing `errUnserved` behaviour (R8), moved earlier, not a new rule |
| `waves.State.Next` | "read by `internal/agent/waves/render.go`", so not dead | A4's "written and not consumed" stands | `git grep '\.Next\b' -- internal/agent/waves` (non-test) returns nothing at `c2aa14027` |
| Gate scope | one gate per task | one gate, a `blocks` list of orders | the plan template's D-items already list several blocked phases; one record with a list avoids copies that can be answered differently |

## Phases

No runnable surface: this document is a schema design. Phase 0 (baseline capture) and the implementation phases are
written after approval stop 1.

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/platform/orch/...
```

## Risks

- **Risk: `mdsmith fix` or `docs-plan` mangles a fenced block nested in a list item, or rejects frontmatter in a
  plan.** Not checked here. Catcher: format one sample plan with `claude-code agents format --path <file>` and
  diff before D2 is answered.
- **Risk: `Budget stall` vs `idle`.** Only the `cutoff` comment (`record.go:60`) and `BudgetIdle`'s comment
  (`retry/budget.go:14`) were read; the exact stall condition was not traced. Catcher: read `I/agent/budget.go`
  around `CutoffCancelled` before the enum is written.
- **Risk: reading this schema as isolation.** `EnvSpec.Environ` starts from the inherited environment and scrubs
  it; `Dispatch.launch` records names and the parent plan's Phase 5 reports the difference, and nothing here
  confines a child. Catcher: that doctor row; switching launches to the computed set is a separate owner decision.
- **Risk: `serve` as the default before it can be counted.** No record marks a leased session today. Catcher:
  `runner: serve` on the record first, then the same 2,022-record style count before D12 option b.
- **Risk: a v1 envelope consumer outside this repo.** Catcher: `git grep '"fallback_from"\|"invoked_model"'` over
  `mods/` and `skills/` before the bump.
- **Unverified.** `inflight.TryClaim` and `docs.ClaimPlanTask` shapes (taken from A2); `Record` v2 keeps every
  process and progress field by name without each being re-read.

## Tasks

None until approval stop 1.

## 9. Missing details and cross-catalog amendments (audit 2026-12-04)

- **Run-level resume exclusion and crash recovery** (`survey-go-projects.md` §Lessons about layout): none of the
  surveyed Go frameworks prevent two concurrent resumes of the same `RunID`. Add `owner_pid int` and
  `owner_start string` (process start token) to `Run` / `run-status`: on `resume`, if the recorded owner process is
  alive, coordinate via `agents msg` and report the live holder (R38, no hard refusal); if the owner process is dead
  or its start token changed, append a `Transition{kind: run, by: owner, why: "takeover"}` and inherit ownership
  atomically. Re-reading `log.jsonl` replays every `accepted` transition so a crashed step with a live child
  re-attaches instead of launching a duplicate attempt.
- **Dispatch reliability, relay-wait and partial-output salvage:** memory records show 51 of 137 opencode Databricks
  runs stalled at 2m0s losing 4k–11k output tokens, and relays handing back before child jobs finish. Specify three
  invariants on `Dispatch` / `Completion`:
  1. **Keep partial text and reasoning on cutoff:** drivers flush streamed `text` and `reasoning` deltas to
     `Dispatch.events.jsonl` as they arrive; a `stall`, `idle` or `deadline` cutoff sets `partial: true` and keeps
     accumulated text instead of returning an empty answer.
  2. **Relay-wait completion invariant:** a relay or sub-orchestrator step never transitions to `passed` while any
     child `DispatchID` in its `Trace` subtree is still `running`; `Completion` records `children_running` if a relay
     exits early so the parent waits or triggers takeover instead of treating an unfinished relay as `DONE`.
  3. **Orphan reaper handoff:** when the reaper marks a `Dispatch` as `lost`, it also records the `Transition` on the
     owning `Step` if the run owner is gone, so `status.json` never stays stuck in `running`.
- **Cross-catalog amendments to reconcile at merge** (collected in [2026-12-04-decisions.md](2026-12-04-decisions.md)):
  - `Budget` moves to `core/meter` and adds `turns`, `spend`, `children`, `depth`, `leaves`; `Dispatch`, `Completion`
    and `Envelope` gain `limit *meter.LimitHit` and `context *meter.Context` (`schema-usage-budgets.md`).
  - `Hop` gains `usage *meter.Usage`, `served_by []LoginCount` and `tries_moved int` (`schema-proxy-router.md`,
    `schema-usage-budgets.md`).
  - `Trace` gains `machine servers.MachineID` (`schema-network.md`).
  - `Stage` gains workflow keys from `schema-workflows.md` and `schema-rtk-skills-index.md` §1.9 (`performer`,
    `context`, `material`, `rubric`, `when`, `over`, `max_parallel`, `order`, `input_from`, `owns`, `include`,
    `check`, `on_fail.then`).
  - `route.Wire` drops `serving` (a `Surface`, not a wire) and adds `invocations` (`schema-access.md`,
    `schema-proxy-router.md`).
  - `Claim` does NOT fold in-flight concurrency slots; those are `slots.Slot` (`schema-proxy-router.md`).
  - `WorkStatus` (`running`/`passed`) versus memory's `JobStatus` (`active`/`completed`) is settled in
    [2026-12-04-decisions.md](2026-12-04-decisions.md).
