---
scope: global
---

# Workflow Reference: Plans, Lanes and the Merge Train

Scope tiers, `graph split`, where plans live, worktree lanes, the commit steps and coordination records. The short
form is the rule: [rules/agents-providers.md](../../rules/agents-providers.md).

## Delegation evidence

`claude-code plan run` gives a successor the checked predecessor revision, check, reported summary, change
assumptions (`decisions`), and unresolved items when available. Reports are not independent proof. A checkpoint under
`runs/deliveries` identifies the repository, collector and order definition. On restart a matching landed receipt and
collector ancestry repair a missed tick. An ambiguous delivery is reported for inspection, not replayed. A confirmed
ejection can be retried.
The run's `integration` result distinguishes a retained collector from `landed` or `already_integrated`; `partial`
describes the task run independently. The finish log records the integration outcome.

Dispatch `evidence.workspace` compares Git-visible state around tool-enabled and read-only work. `changed` includes HEAD-only
movement, so `delta` can be empty. When workspace is known, `changed` matches `delta`; when unknown, it falls back
to git status. Unavailable or incomplete observations are unknown. Bounds are 2 MiB of status output, 2048 dirty
paths and 16 MiB of content. Read-only runs record `read_only_violation` (`false` when unchanged, `true` when mutated);
empty successful runs with an unchanged workspace record `silent_no_op`.
An absent `terminal` means no driver observation; `confirmed` refers to an end signal, not a successful answer.

In-session DAGs (`run_goroutines`, `internal/workflow`) support Airflow-style `trigger_rule` (`none_failed` default,
`all_success`, `none_failed_min_one_success`, `all_done`, `one_failed`, `one_failed_eager`, `first_success`, `quorum`),
bounded per-task `retries` (up to 5 with
cancellable exponential backoff), and XCom-style dependency spilling (`CODEMODE_DEPS_FILE` when serialized upstream
outputs exceed 16 KiB). Multi-provider subagent fan-outs use `Runner.AdmissionLimit` so per-provider bulkheads
(`ProviderSlots`) do not cause head-of-line blocking for leaves targeting other providers.

## Runtime contracts (`internal/workflow`)

`Engine` runs skill stages; `Workflow[S]` composes state-based orchestrators; `Step[In, Out]` composes typed leaves
and patterns. `Leaf` copies its construction spec and takes only input, ID, and a nonempty Base override from the
run brief. Its derived output schema is sent to Launch and used to validate structured output. Schema construction
errors fail every run before launch. Caller cancellation during slot acquisition is a failure value with no Go error.
`Result.Leaves` preserves failures in plan order. FanOut, GoroutinesPool, and Waves return no dispatch ID;
Tournament retains its selected member's ID. A nonempty leaf patch has
no apply status until consolidation; an empty patch is `ApplyEmpty`. `touchedPaths` reads both sides of rename/copy
headers and recognizes equal paths in `diff --git a/P b/P` without splitting filenames on spaces.

### Slots, retries, and scheduling

`Config.Slots` defaults to 4. `MaxSlots > Slots` enables adaptive concurrency with optional `MinSlots`.
`SlotWait == 0` adds no slot timeout; context cancellation and Runner.Stop still end the wait. `ProviderSlots` keys
are `provider/profile` or `provider`, with the profile-specific entry taking precedence. Provider admission comes
before global admission so a saturated provider does not hold a global slot while waiting. Only executing leaves
hold slots. With provider bulkheads, `AdmissionLimit` admits up to `max(capSlots*4, 16)` scheduler goroutines,
bounded by the task count; without them it admits at most `capSlots`.

`Spillover` can choose another route after rate-limit, quota, or transient errors. `MaxSpillovers` defaults to 1 when
the callback is set. `Cooldown` defaults to 2 seconds; negative disables that pause. A custom `Mint` can ensure
cross-process IDs; the default minter ensures uniqueness only within that Runner. Runner.Stop is final, cancels
active leaves, discards their patches, and waits for release. Leaf cancellation uses `context.AfterFunc` on the
runner's halt context; the registration is stopped when the leaf ends. For a launched leaf, Error runs before After
when its outcome has an error; After also runs when Before is nil. Slot holders update their own running entries
under `stopMu.RLock`; Stop reads the entries under the exclusive lock.

Engine stage retries are capped at 5. `Engine.RetryBackoff == 0` uses the pool cooldown when configured, otherwise
2 seconds; negative disables waiting. Backoff doubles up to 1 minute and adds half-to-full jitter to spread retries
across slices. Stage limits populate `StageReport.LimitsHit` as report-only observations. In-process DAG task retries
use a separate 500 ms default delay, capped at 30 seconds; negative delay disables waiting.

`Scheduler.Land` runs after an order passes and before its final transition is recorded; a landing error fails the
order. A failed order stops its dependents while independent orders can continue. Ready is derived rather than
logged, so run-log transitions can go directly from pending to running. Finish events are stored in `finish.jsonl`
outside transition replay. `DecodeHandback` strips the roster's final `UNFIXED:` line before decoding JSON.
Inspect notes are informational and do not change the inspect exit status.

### Fan-out, loops, and nested workflows

`Options.Policy` defaults to `FailFast`: a failed member cancels siblings. `CollectAll` retains every result, with
mixed success and failure reported as partial. `BestEffort` requires `max(1, MinSuccess)` non-failed members.
`Merge` folds delivered outputs in declaration order; errors are conflicts. `Consolidate` runs once with one Part
per member in declaration order. The fan-out timeout covers members; merging and consolidation follow it under the
caller context so completed outputs remain available. Each member receives isolated input; leaves mint their own IDs,
its Part.Base is the revision its patch was computed against. A nil Wave.Opts inherits WaveOptions.FanOut, and
WaveOptions.NextBase can advance the base after consolidation. Tournament allows overlapping owns because it
keeps only the selected patch. Its Judge receives non-failed candidates in plan order and returns a Candidate.Index;
without a Judge, the first delivered candidate wins.

`LoopOptions.Bound < 1` fails at Run. Timeout covers all rounds; Until runs after non-failed, non-Done rounds.
NextBase advances the base before another round. A context spent between rounds starts no leaf and mints no ID;
interruption before round 1 reports no leaves. Result.Loop records the exit and round count. UntilTokens reads
cumulative leaves without internal state; UntilUnchanged uses JSON output as the default key and resets at round 1
for sequential reuse.

`SubWorkflowOptions.Name` overrides the nesting segment, otherwise doc.Name is used. MaxDepth falls back to
Engine.MaxDepth, then DefaultMaxDepth (10). OnEvent joins the engine and parent observers. Without ToVars, input
is JSON-decoded into Vars, falling back to an `input` value when map decoding fails. Without FromReport, Outputs
is JSON-decoded into the typed result.

### Stream delivery

`RunStream` defaults to a 64-event channel. Backpressure retains coalesced text in the sink rather than blocking
producers. The inflight flag prevents direct delta sends from overtaking a popped event. Cancellation still prefers
delivery to a ready reader; a terminal event gets a 250 ms delivery window after cancellation. BridgeEvents maps
events to telemetry spans; attach its callback to Engine.OnEvent, SubWorkflowOptions.OnEvent, or WithEventEmitter
and defer its cleanup function.

`claude-code review run --reviewers 2 --require-all` requires both requested families to judge each shard.
`--quorum 2` asks for at least two distinct judgments per shard. These alternatives require model reviewers.
By default a slower reviewer can be hedged once a peer judged the shard, but a genuine error still counts.
Open findings above the selected bar and interruptions take precedence over a clean vote. Round `coverage` lists
families, lenses, failures and hedges. Test-change advisories identify candidates for inspection, not findings.

### Task owner and `plan trace`

`plan run` sets `subagents.Trace.Owner` to the `ids.TaskRef` `<plan id>/<task id>` for every order. The owner is
stable across reruns of the same plan; `Trace.Order` is per run. It reaches child processes as `CLAUDE_CODE_OWNER`.
A session outside a plan task has no owner.

- **Records that carry it:** dispatch records, run logs, lane records, land receipts, review ledgers (owner
  `<plan id>/review`), file claims and proxy leases.
- **Commit trailer:** plan-order lane commits and plan review-fix commits carry `Owner: <ref>`.
- **Listing:** `claude-code plan trace <ref> [--state-dir D] [--root R] [--format text|json]` lists the dispatches,
  runs, lanes, receipts, commits, handoffs and reviews that name the ref.
- **Renames:** the `owner` actor is `ActorPlan` (`plan`); `Run.Owner*` is `Run.Runner`, `Run.RunnerPID` and
  `Run.RunnerStart`; the run log's process identity is `ResumeRunner`; `Claim.OwnerStart` is `Claim.HolderStart`.
  Rows written under the old names still decode.

## Workflow

Classify -> review -> intel -> research + plan -> refine -> dispatch -> lane gate -> land -> doc-sweep -> clean/push.
The source of this line is `skills/lifecycle.yaml` (each phase's workflow and the artifact kinds it consumes and
produces); `claude-code workflow inspect` prints it as a table with its findings (`--lifecycle <file>` checks a copy).
Skip phases outside the request; a finished edit is committed only where the project's rule says so (`CLAUDE.md` →
Working guidelines). Fix post-land issues in new commits rather than reverting peer work.

### Scope tiers and `claude-code graph split`

- `TRIVIAL`: single-line fix, typo, or rename; direct execution; `go build ./... && go vet ./...`.
- `LOW`: one directory or `<= 5` files in a single package; direct or single lane.
- `MEDIUM`: 2+ directories with `> 5` files, or 2-3 packages; parallel worktree lanes ordered by wave.
- `HIGH` / `EPIC`: `4+` packages or cross-subsystem changes; dated plan in the plans directory plus
  wave-dispatched worktree lanes.

The main session writes the plan itself (rules: `agents/Plan.md`); it dispatches the `Plan` agent only while it is
busy finishing another task.

Use `claude-code graph split <path>...` (`--by layer|level|dir`, `--max-parts`, `--max-packages`, `--max-waves`,
`--format text|json|mermaid`) to partition scope into disjoint `Part`s:

- **Waves are import levels (or layers from `internal/assets/layers.toml`), lowest first:** packages within the same
  wave have zero imports between them (`intra_wave_edges: 0` by construction).
- **Disjoint ownership:** each package belongs to one part; `Part.owns` lists non-overlapping files, `Part.depends_on`
  names earlier waves only, and `Part.callers` lists external importers outside the scope.
- **Indirect overlaps:** `claude-code graph overlaps --tasks <file|->` computes cross-task `imports`, `calls`, and
  1-hop `co_change` overlaps so dependent tasks are ordered into sequential waves or grouped into a shared lane.

## Where Plans Live (`PLANS_DIR` and `PLAN_DRAFTS_DIR`)

`internal/platform/paths.ResolvePlans` (`claude-code paths plans`) is the single resolver for finished plans and plan
drafts across the CLI, hooks, and agent launchers:

- **Environment variables & precedence:** CLI flag (`--plans-dir`, `--drafts-dir`) -> process environment (`PLANS_DIR`,
  `PLAN_DRAFTS_DIR`) -> vault environment (`claude-code vault set --env PLANS_DIR ...`) -> defaults by repository name
  (`<config dir>/plans/<repo name>/` and `<config dir>/plans/<repo name>/drafts/`; the name is origin's
  repository name, else the checkout folder's). Relative values resolve against the repository root.
- **Fixed per session:** a session resolves both directories at startup and keeps them for the session lifetime.
- **Naming and drafts:** finished plans in `plans/<repo name>/` use `YYYY-MM-DD-<slug>.md` and are listed in its
  `README.md` (`make docs WHAT=plan` reports unindexed or misnamed files and exits 0, R40). Unapproved drafts and
  design-leaf outputs live under `plans/<repo name>/drafts/`, never directly in the plans directory.

```bash
claude-code paths plans [--plans-dir <dir>] [--drafts-dir <dir>] [--root <dir>] [--format text|json]
```

## Writing a Plan (`internal/dispatch/plan`)

Three parts: `docs/templates/plan.md` is the shape, `agents/Plan.md` holds the rules, and `internal/dispatch/plan`
generates and checks the draft.

```bash
claude-code plan new <slug> --title "<title>"     # dated draft from docs/templates/plan.md, in the drafts directory
claude-code plan check <draft> [--format json]    # stage (context|decide|tasks|ready), findings, next; exits 0
```

- **Generated in Go:** `plan new` fills the id, date, snapshot and repository (`plan.Scaffold`) and never replaces an
  existing draft, so the same command resumes one.
- **Stage from the file alone:** `plan check` reads a draft against the template (`plan.ShapeOf`, `plan.Check`):
  frontmatter keys, required sections, template lines left in place, task blocks without `owns` or `verify`,
  undeclared gates. A template edit changes the check with no build, and nothing is stored beside the draft.
- **Verify commands:** a task's `verify` that starts a command by a relative path git does not track (`bin/mdsmith`,
  `./bin/mdsmith`; `bin/` is git-ignored) is reported low, since lane worktrees lack it; call it by name on `PATH`.

## Widening an order's owns (`needs_owns`)

A plan order edits only the paths in its `owns`. When a change needs another path (a signature change reaching a
caller outside `owns`), the leaf stops before editing it and hands back `NEEDS_CONTEXT` with the paths in
`needs_owns` (`subagents.Handback.NeedsOwns`). `internal/workflow` acts on that field once per order per run; the
summary text is never parsed:

| Requested paths | Result |
| --- | --- |
| Repository-relative, not root-shared, and no live order owns an overlapping path | `Order.Owns` gains the paths and the same order is dispatched again once; the run log records `widened owns: <paths>` |
| A pending, ready or running order owns an overlapping path | The order is recorded as `stopped` with `waiting on [<orders>] for owns: <paths>`, then runs again widened once every owner has passed |
| A root-shared path (`go.mod`, `go.sum`, `internal/assets/layers.toml`, `README.md`, `Makefile`, `CLAUDE.md`, `internal/cli/root.go`), a path outside the repository, or a second request in the same run | The order stops with the reason naming the paths, as for any `NEEDS_CONTEXT` hand-back |

- An owner that ends without passing ends the wait and the waiting order stays stopped.
- A path owned only by an order that already follows the requester (through dependencies or another wait) is granted,
  since that order has not run yet and the wait would deadlock.
- The second dispatch reuses the order's lane and metadata ref instead of creating one, and the lane's recorded
  `Owns` is rewritten to the widened set (`planLanes.syncOwns`, `internal/cli/order_run.go`), so the landing commits
  the added files.
- The field's contract and the leaf's side of it: [agents.md](agents.md#the-one-contract-internalcoresubagents).

## Worktree Lanes & Speculative Merge Train (`internal/dispatch/lane`)

Parallel tasks and isolated edits run in linked git worktrees under `~/worktrees/<repo>/<lane>`:

- **Seeding (`dispatch/lane`):** worktrees copy heavy untracked directories (`node_modules`, `.venv`, build caches)
  using `cp -c` on macOS or `cp --reflink=auto` on Linux, falling back to a normal copy.
- **Per-task collector sync (`lane.SyncTarget`):** after each plan order lands on `<slug>-collector` (and when opening
  or finishing the collector), `planLanes.syncCollector` fast-forwards or cleanly merges the target branch into the
  collector under the branch leader (`fast_forwarded`, `merged_target`, or report-only `conflict_deferred`), keeping
  landed task SHAs intact ahead of the single shared end-of-plan review.
- **Git-ref CAS state machine (`internal/tools/gitx`):** queue, stacking, review, and receipt transitions use
  atomic `git update-ref --stdin` compare-and-swap without application filesystem lock files (R40):
  - `refs/lanes/<lane>/parent` — JSON `{schema: 1, parents: []LaneName}` for stacked lanes.
  - `refs/lanes-review/<patch-id>` — content-addressed `ReviewVerdict` (`schema: 1`); survives rebase when patch-id is
    unchanged.
  - `refs/land-queue/<target>/<20-digit-ns>-<lane>` — FIFO land queue entry pointing at the lane tip OID.
  - `refs/lanes-train/leader` — one repository merge-train leader lease carrying its target; same-host liveness uses
    `platform/proc.Alive(pid, start)`, while foreign-host leases expire after 1 hour.
  - `refs/lanes/<lane>/landed` and `refs/lanes/<lane>/ejected` — terminal `LandReceipt` refs (`schema: 1`), paired with
    the append-only monthly ledger at `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl` (`lane-receipt` v1). Terminal
    receipts are never written as Markdown files in `memory/`.
- **Speculative Ladder Merge Train (`dispatch/lane`):**
  1. Enqueues the lane and claims or yields the non-blocking leader lease.
  2. Stacks queued lanes in memory using `git merge-tree --write-tree`; any lane that conflicts against the prior rung
     is ejected immediately (`Result: ejected`) without stalling earlier rungs.
  3. Verifies the stacked tip in one leased `dispatch/lane` Pool worktree using `RunGate`
     (`go build ./...` then `go vet ./...`, or one configured shell command). Failed batches are bisected sequentially;
     verdicts are cached by tree, and a lone failing lane is ejected only after the starting target passes its gate.
  4. Fast-forwards `<target>` atomically to the passing result, retaining later passing lanes after bisection, and records
     `refs/lanes/<lane>/landed` + `<StateDir>/lanes/<repo>/landed-YYYYMM.jsonl`.
- **Safe cleanup (`dispatch/lane`):** removes only merged (or explicitly abandoned) worktrees whose known local owner
  (`PID` + `Start`) is no longer alive; retains locked, primary, unknown-owner, foreign-owner, and live-owner worktrees.
  Dirty worktrees are retained unless Force is explicitly set.

## LAST-MILE

Check the project's commit rule first (`CLAUDE.md` → Working guidelines): the harness repository commits verified work
without asking; another one follows its own instructions, and the user is asked when they do not say. Before committing:

1. Run `rtk git status` and `rtk git diff` to separate your owned edits from any peer or owner changes.
2. Verify `go build ./... && go vet ./...` and inspect staged diffs to ensure no secrets or unintended files are
   included.
3. Stage named files only (`git add <file>...`, never `git add -A` or `git add .`).
4. Write a concise Conventional Commit message (`<type>[scope]: <description>`) with **zero AI-attribution footers**.
5. Report commit SHA, verified commands, and any untouched files.

## Shared Checkout and Coordination (`internal/dispatch/coord`)

A change you did not make belongs to the owner or a peer session: never revert, overwrite, or clean it up. Multi-session
coordination records (`claims.go`, `messages.go`, `asks.go`, `failures.go` under `<StateDir>/coord/`) report active
file claims and peer messages as advisory context (R40) and never block edits or commits.
