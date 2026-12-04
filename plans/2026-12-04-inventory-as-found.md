# Inventory of the old harness, as found

Date: 2026-12-04. Facts from code scans of `/Users/edotau/.claude`; nothing here is a proposal. Reference only: the
new harness ports none of this code.

Paths are relative to `/Users/edotau/.claude/`. These sections are the input to the schema design; nothing here is a
proposal.

## A1. Memory

**Source of truth.** `state/memory.db` (sqlite via `internal/platform/sqlite`, `user_version` 9, package
`internal/memory/shadow`). Typed bank files and archives are exported to Markdown from it; outside edits to the
Markdown are imported before each write (`BankStore.Apply`, `ExportGuardLocked`, `settleDB`). Note and record folders
are imported and checked, never rewritten. The Markdown store is its own git repo (`memory/.git`).

**Tables.** `docs(path PK, kind, header, hidden, grammar, frontmatter)`; `entries(rowid PK, doc→docs, id, seq, kind,
lines, date, area, version, deleted, uid)` with unique `(doc, seq)` and unique `uid`; `entries_fts` (fts5 over lines,
area, doc); `conflicts(entry_rowid, peer_origin, peer_seq, payload, at, resolved, kind, doc, entry_uid, op,
base_version)`; `conflict_archive`; `vectors(entry_rowid, model, dim, vec, minted_at)`; `meta(key, value)`;
`embed_meta`, `embed_rows`, `embed_claim`.

**Enums.** `docs.kind`: `bank`, `archive`, `note`, `record`. `docs.grammar`: `dated`, `bullets`, `sections`.
`entries.kind`: `heading`, `bullet`. `conflicts.kind`: `envelope`, `deleted-outside`, `both-changed`,
`changed-during-export`. Entry type (search view): `decision`, `convention`, `progress`, `session`, `context`,
`topic`, `knowledge`. Search bank: `home`, `archive`, `native`, `knowledge`, `techdebt`.

**Write unit.** `Op{Op, Target, Section, ID, Read, Title, Text, Reason, By, Note}` in `Batch{Ops, Candidates,
PlanTasks}` (`internal/memory/ops.go`). `Op`: `add`, `update`, `supersede`, `close`, `noop`, Go-only `archive`. Close
reason: `done`, `stale`, `superseded-by`. Target: `activeContext`, `progress`, `decisionLog`, `conventions`,
`sessionHistory`, `feedback`, `note`, `techdebt`. Sections: activeContext {Current Focus, Open Questions, Blockers,
Next Steps, Parked}; progress {What Works, In Progress, What's Next, Known Issues}. Caps: 60 ops, 1200 chars text.

**Ids.** Stored id: 8 hex in `<!-- id:xxxxxxxx -->`, minted at settle, only in decisionLog, sessionHistory,
conventions. Derived ref: `z` + 8 hex of the normalised block hash, never stored. So one entry can be named two ways.

**Frontmatter (notes).** Read: `name`, `description`, `metadata.modified`, `metadata.pinned`, `harness_kind`.
Written: `metadata.type`, `metadata.class`. Observed `type`: `feedback`, `project`, `reference`, `user`; `class`:
`correction`, `preference`, `process`, `tooling`. `node_type: memory` also appears. Keys are never validated. There
is no `[[wikilink]]` parser; pointers are Markdown links.

**Bank layout.** Typed files with caps: activeContext 80 lines, progress 60, decisionLog 200, conventions 80,
sessionHistory 30 entries, then rotation to `archive/<name>-<yyyy-mm>.md`. Folders: archive, handoffs, reports,
knowledge, feedback, notes, worktrees, techdebt. Generated: `catalog.md` (whole rewrite), `index.md` (append-only),
`MEMORY.md` (caps 120 lines / 12 KB).

**Operations.** Search: BM25 (k1 1.5, b 0.75, title ×3), follows replacement chains to 8 hops. Prompt recall:
keyword-only, 2 bodies + 3 pointers in 600 chars, per-session seen set. Dispatch recall: up to 3 pointers in 1 KB.
Update (session end): model returns a JSON `Batch` against `BatchSchema()`, one retry, then fallbacks; triggers
`stop`, `pre-compact`, `session-end`; status `pending`, `ok`, `failed`, `blocked`. Dream: every 24 h; triggers
`manual`, `session-start`, `schedule`; outcome `ok`, `noop`, `failed`; `DreamResult` record. Handoff: typed
`Handoff{Session, Task, Scope, Files, Discoveries, WorkDone, Status, Next}` and `CompactHandoff`.

**Reply tags.** `DECISION:`, `BUG:`, `NEXT:`, `NOTE:` → `TagEvent{Event, Text, At}` in `tags-<sid>.jsonl` →
decisionLog, progress Known Issues, activeContext Next Steps, conventions.

**Other state files (mostly unversioned text).** `recall.idx` (custom binary BM25 index), `recall-learning.json`,
`queue/` jobs `{Schema, Kind (update|dream), Key, Args, CWD, Enqueued, NotBefore, Attempts}`,
`dream-results.jsonl`, `update-results/update-result-<sid>` (key=value), `stamp-<sid>` and `count-<sid>`
(pipe-separated), `access/home.log`, `recall-seen/<sid>`, legacy `embeddings.db` (bbolt).

## A2. Hooks

**Declaration.** `EventSpec{Name, Event, Matcher, Budget, Blocks, Agents, Hosted, Plugin, StatusMessage, Async,
FailExit, Raw, BlockJSON}`, `Group{Name, Events, Gate, AgentOnly}`, `Hook{Type, Command, Timeout, Async,
StatusMessage}`, `MatcherGroup{Matcher, Hooks}` in `internal/platform/settings/hookspec.go`.

**Events.** PreToolUse, PostToolUse, PostToolUseFailure, SubagentStart, SubagentStop, SessionStart,
UserPromptSubmit, Stop, SessionEnd, PreCompact, WorktreeCreate, WorktreeRemove.

**Groups → modules.** safety {safety-scan}; rtk {rtk-rewrite}; docs {docs-placement, docs-plan}; dispatch
{dispatch-effort, dispatch-failure, dispatch-workflow, dispatch-stop, dispatch-handback, bash-timeout}; paths
{paths-resolve}; guidance {guidance-recall, guidance-path}; msg {msg-inbox, msg-inbox-start}; memory {memory-update,
memory-start, memory-recall, memory-end, memory-compact}; format {format-stop}; review {review-simplicity,
review-handback, review-grep-exit, review-notified, review-decide}; worktree {worktree-create, worktree-remove,
worktree-busy, worktree-fixnow, worktree-claim, worktree-claim-check, worktree-clean-end}; lane {lane-land,
lane-land-queue}; secrets {secrets-out, secrets-end}; web {web-tavily}; codex {codex-agent-route,
codex-routing-result, codex-routing-start, codex-subagent-start}.

**Surfaces.** `native`, `hosted`, `plugin`; `SpecsFor(agent, surface)` decides applicability. Agents: claude, codex,
copilot, gemini, opencode, pi.

**Runtime input.** One struct for every event: `core.Input{SessionID, CWD, TranscriptPath, ToolName, HookEventName,
StopHookActive, Prompt, Source, AgentID, PermissionMode, AgentTranscriptPath, Trigger, BackgroundTasks, Raw,
Invalid}` plus an untyped `doc map[string]any`. About 60 event-specific keys are read from the map
(`tool_input.*`, `tool_response.*`, `tool_use_id`, `model`, `agent_type`, `worktree_path`, ...). No per-event struct.

**Runtime output.** `Result{Decision (Allow|Ask|Block), Reason, Context, SystemMessage, UpdatedInput,
UpdatedToolOutput, Stdout, Stderr, ExitCode, Rule, Verdict, Legs, Floor}`, rendered per vendor: claude
`hookSpecificOutput{permissionDecision allow|deny|ask, ...}`; codex same with ask→deny; copilot flat with ask→deny;
gemini `{decision: deny|continue}`.

**State.** Telemetry `state/harness/hooks/telemetry-YYYYMMDD.jsonl` (`telemetryLine{t, event, module, ms, outcome,
sid, tool, rule, verdict, ...}`; outcome `ok`, `deny`, `block`, `overrun`, `panic`, `dropped`). Failures
`state/harness/notices/failures/failures.jsonl` (`Failure{ID, Kind, Subject, Summary, Log, Time, Seq, Repo, State,
Job}`; kind `audit`, `lane_gate`, `plan_verify`, `bench`, `dispatch`, `contract`, `proxy_down`, `proxy_5xx`,
`hook_p95`, `overlay_unknown_key`). Asks `Ask{schema, ts, session, id, text, status}`. Claims `claim{schema, path,
agent_id, ts, owner_start}`. Notices `Notice{schema, ts, from, kind, text}`.

**Hook ↔ memory / orchestration.** memory-start → `StartSession`; memory-recall → `PromptRecall`; Stop →
`recordTags`, `DispatchCheckpoint`, `UpdateIfNew`; dispatch-effort → `AgentRecall` appended to the spawn prompt,
`inflight.TryClaim`, `docs.ClaimPlanTask`; claim-check → `worktree.ScanClaims`; lane → `train.ListQueue`.

**Gaps.** Untyped event payloads; the leaf `*.meta.json` decoded by two different ad-hoc structs; six different
status vocabularies (decision, verdict, telemetry outcome, update status, dream outcome, failure job state);
`state/memory.db` and most state files have no registered schema version.

## A3. Authentication and credentials

**Registry.** `Registry{default, fallback, providers, opencodePlugins, agentPlans, agentPlanFormat, routing}`;
`Provider{provider, login, protocol, base_url, routes, auth, tokenCommand, models, headers, opencode_fallback,
opencodeID, preset, host, cliProfile, env, modelPrefix, options, concurrency}`; `Auth{type, header, env, file,
command, ttl, login, refreshCommand, clientId, spClientId, accountId, workspaceId}`; `Options{wire, warehouse_id,
prices, google_tools, last_resort, disabled}` (`internal/routing/providers/providers.go`, `preset.go`). Built-ins in
`internal/assets/providers/defaults.json`; the vault overlay replaces a named row whole (no field merge), `null`
removes it; Databricks rows exist only in the overlay.

**Enums.** Auth type: `oauth`, `m2m`, `pat`, `key`, `cli`, `none`. Header style: `x-api-key`, `bearer`. Wire:
`anthropic`, `openai`, `responses`, `gemini` (plus `invocations` in `served` only), Databricks `serving`. Provider
keys: `anthropic`, `databricks`, `github`, `openai`, `google`, `magnitude`. Identity: `user`, `sp`. Pools: `claude`,
`native`, `hybrid`, `databricks`, `auto`. Billing: subscription, credits, free.

**Vault.** bbolt `state/vault.db`, schema 8; buckets `env`, `overlay` (keys `providers`, `agent-records`,
`discovery-models`), `secrets`, `cache`, `settings_backups`, `meta`. `Record{ct, value, kid, prefix, len, label,
set_at, verified_at, verify_status}`. `AgentRecord{model, effort, context, route, fallbackRoute, aliases, launch{env,
args}, extras}` with `route.Route{endpoint, provider, profile, identity, account, host, remote}`. Sealing: AES-256-GCM,
HKDF-SHA256 subkey from a root key held in env `HARNESS_VAULT_KEY`, the OS keyring, or a key command. Secret name:
`<PROVIDER>_<PROFILE>_<AUTH>` (profile dropped when equal to provider), plus `_M2M_ACCESS`, `CLAUDE_CODE_ROUTER_SECRET`,
`HARNESS_PROXY_CLIENT_<NAME>`.

**Acquisition.** `Credential(ctx, p)` → `Authorize` / `SetCredential`. `none`: no credential. `cli`: passthrough of
the client's own login. `key`: env, vault, file, or `auth.command`. `pat`: sealed value. `m2m`: client-credentials
mint, sealed access token. `oauth`: PKCE browser login, refresh-token mint, paired service principal tried first.
Token cache with TTL and stale window; expiry records `cache/token-expiry/<name>.json` `{schema, exp, method}`;
keepalive refreshes under 15 minutes remaining.

**State today (six vocabularies).** `AuthVerdict`: `ok`, `needs_login`, `rejected`, `transient`. Probe: `login`,
`verified`, `rejected`, `unreachable`, `unverified`. Router `Verdict.status`: `ok`, `auth`, `unknown`. `CredSource`:
`vault`, `env`, `command`, `auth.file`, `cli`, `none`, `missing`. `UnacceptedKind`: `prefixed`, `unserved`, `cold`,
`unknown`. `ModelRoute.Served`: `no`, `unverified`. "Is this login dead" is stored in four places with different
lifetimes and keys: `cache/login-state/<profile>.json` (10 min), `quota.json` `auth_reason` (6 h), `quota.json`
`Verified` (15 min / 30 s), vault `verify_status` (6 h).

**Served models.** `ServedModel{id, task, ready, api_types, model_class, context, output}` in
`preflight/served-<profile>.json`, TTL 24 h. `AcceptModel` refuses with `UnacceptedKind` and nearest ids.

**Proxy.** A child presents one of: the machine-wide router secret; a per-run session token `cct_…` with
`SessionClaims{p (profiles), f, pid, s, iat, exp, n, fz (fence), fo}` bound to the process and scoped to
`/p/<profile>/` routes; an editor client token `cck_…`. Upstream auth is added by the proxy; client auth headers are
stripped.

**What each child sees.** Proxied launch: only the session token (claude `HARNESS_PROXY_API_KEY` + `apiKeyHelper`;
codex `HARNESS_CODEX_API_KEY`; copilot `COPILOT_PROVIDER_BEARER_TOKEN`; gemini `AGY_LLM_GATEWAY_API_KEY`; opencode
`HARNESS_OPENCODE_API_KEY`; pi `models.json` reference). Direct launch: the real upstream credential in the same
variables.

**Identity.** `Provider.Login` (GitHub user) and `Auth.Login` (CLI agent name) share one word for two meanings.
Copilot account resolution order: pinned row login, copilot config, vault token, gh active, env.

**Gaps.** No single "reachable now" fact; oauth is spelled `oauth`, `u2m`, `databricks-cli` and `user` in different
packages; ready-state checks disagree (`IsReady` treats empty as READY, `ReadyChat` requires `READY`); about ten
decisions made by matching error text; Claude children keep `HARNESS_VAULT_KEY` and `resolve --secret --profile <any>`
has no scope check, so a tool subprocess under Claude can read any profile's credential; direct-mode launches put the
real key in the child's environment.

## A5. Network, servers and pairing (inputs gathered 2026-12-04)

**Priority: nice to have (owner, 2026-12-04).** The network catalog is recorded for later; it is not part of the core
schema work (route, orders, access, memory and hooks) and nothing in the core depends on it.

**Ruling: Tailscale is always available (owner, 2026-12-04: "I don't accept that Tailscale is not allowed").** The
"fallback for networks where Tailscale is not allowed" was a premise I introduced in the research and design briefs;
it is struck. Consequences for the network catalog (`2026-12-04-schema-network.md`): its decision D12 (fallback
without Tailscale: ssh stdio, LAN mTLS, or none) is void, and the ssh-stdio transport is not a pairing fallback.
The transport is Tailscale. The existing `--host` ssh paths stay as they are today; they are not part of pairing.
The `lan`, `relay`, mDNS and mTLS options are dropped, not kept as reserved enum values.

**Owner's direction.** "We're crossing into servers; the network piece is next." Start from `internal/remote`, the
earlier draft `plans/claude-code/2026-12-04-pairing.md` (Orca-style pairing), Tailscale ("which we also have"),
"really consider the mobile pairing option", and "consider many other implementations but limited to what we can do
in golang". opencode's role is a programmable agent server (`opencode serve`); `coworker` is retired.

**Existing pairing plan (decided D1–D7, nothing built).** One listener package `internal/remote/network/pair/`
serving HTTP JSON plus Server-Sent Events, bound to this node's tailnet IPs and loopback. Admission levels (vault env
`PAIR_AUTH` and `--auth`): `tailnet` (default; LocalAPI `whois` user equals this node's user), `cached` (tailnet check
plus a device token redeemed from a single-use code, hash sealed in the vault), `always` (fresh host approval per
connection). Loopback clients use the router secret or session token. Scopes per device: `view` (read API and events)
or `drive` (adds `messages.send`, `dispatches.start`). API: `GET /v1/status` `{protocol, minClient, capabilities[],
host, level}`; `POST /v1/rpc` methods `sessions.list`, `agents.tree`, `dispatches.get`, `messages.read`,
`messages.send`, `dispatches.start`; `GET /v1/events` SSE types `snapshot`, `status`, `output`, `message`, `done`,
`reset` with `Last-Event-ID` resume; `POST /v1/pair` redeems a code. Records `state/harness/pair/runtime.json`,
`state/harness/pair/peers/<id>.json`. Verbs `network pair serve|status|connect|offer|list|revoke|approve`, and
`--peer <name>` on `agents tree|status|wait|msg|dispatch`. Out of scope there: a relay, a web or mobile UI,
off-tailnet clients (QR with pinned X25519 key, SPAKE2 short code, Ed25519 device keys were listed as later options).

**Facts the pairing plan established.** The proxy binds `127.0.0.1:18765` and refuses a non-loopback Host;
`OwnerHosts` lists same-user online tailnet peers; a LocalAPI client exists but has no `whois` call; revocable hashed
client tokens exist (`MintClientToken`, `RevokeClientToken`); sessions, tree, dispatch records and events, and chat
logs are readable stores; a posted message reaches a session only at its next prompt or session boundary;
`coder/websocket` is only an indirect dependency.

**Orca (docs).** A server keeps projects, worktrees, terminals and agent sessions; a client is the UI. `orca serve`
runs headless (default port 6768), installable as a LaunchAgent or systemd user unit. Pairing: the server generates an
access link (Tailscale address preferred) that the client pastes; each paired client gets its own revocable token
listed under "Shared Server Access". Mobile: iOS and Android app; `--mobile-pairing` prints a mobile-scoped QR and
link; the QR expires after 10 minutes; the exchange yields a device token; push when an agent finishes; the phone can
reply to waiting agents and view scrollback; "Orca Relay" is preferred for mobile when available (mechanism not
documented). SSH targets are a separate path that installs a managed server on the remote.

**How other tools pair (docs).** Claude Code Remote Control and VS Code tunnels: outbound-only connection to a vendor
relay, authenticated by the same account on both ends, URL or QR to open. Syncthing: device id is the hash of a
certificate, accepted only if listed; discovery and relays are untrusted. Magic Wormhole: single-use short code via a
mailbox server. Zed and JetBrains: SSH with a server binary on the remote. tsnet: an embedded tailnet node in the Go
process, `WhoIs` gives the peer's user.

**Go building blocks (module, licence).** `tailscale.com/tsnet` and `tailscale.com/client/local` (BSD-3);
`golang.org/x/crypto/ssh`; `github.com/coder/websocket`; `github.com/quic-go/quic-go` (MIT);
`github.com/pion/webrtc/v4` (MIT); `github.com/libp2p/go-libp2p` (MIT); `github.com/grandcat/zeroconf`;
`github.com/hashicorp/yamux`; `github.com/schollz/pake` (MIT); `github.com/psanford/wormhole-william` (MIT);
`github.com/skip2/go-qrcode` (MIT); `github.com/go-webauthn/webauthn` (BSD-3);
`github.com/SherClockHolmes/webpush-go`; mTLS with `crypto/tls` and `crypto/x509`.

**Pairing designs compared (research).** (1) Tailscale via the installed binary and `whois`: small, no new
dependency, needs Tailscale on every device. (2) tsnet embedded node: each instance becomes a tailnet node. (3) SSH
with the harness on both ends, JSON-RPC over stdio: works where SSH is allowed, poor for a phone. (4) mTLS with a
pairing code that pins a certificate: no third party, needs a reachable address. (5) Noise or PAKE with mDNS: LAN
only. (6) Outbound WebSocket to a relay both sides dial: works on corporate networks, needs a relay to run.
(7) WebRTC data channel: needs signalling and often TURN. (8) libp2p: large dependency. Phone: (a) a web page served
over the tailnet; (b) a QR carrying a one-time token; (c) push by ntfy or Web Push with a link back; (d) passkey
approval.

**Unconfirmed in research.** Tailscale Serve identity headers and Taildrop details; iOS requirements for Web Push;
relying-party rules for passkeys on a tailnet hostname; libp2p hole punching.

## A4. Orchestration

`I/` = `internal/`.

**Units and where they live.** Plan and task: Markdown checkbox lines parsed into `plans.Task{ID, Title, Owns, Sha,
Claim, Lane, Done, Dropped, InProgress, ...}` (`I/dev/plans/plans.go`); no status enum, state is derived from marks on
the line. Wave view: `plans.WaveTask{id, wave, agent, profile, owns, task, verify, findings, leaf, manual, done,
blocked_by, blocked_text}`, `Wave`, `WavePlan`. Partition: `PlanPartition{tasks, lanes, collectors, levels, waves,
critical_path, blockers, held, hot, indirect_overlaps}`, `PlanLane`, `PlanCollector`. Wave run: `waves.State{plan,
next, base, collector, dirty, waves}`, `WaveState`, `LeafState{id, agent, profile, dispatch_id, status, verdict,
owns, fingerprints, ...}`. Dispatch: `agent.Record` (one JSON per dispatch; `parent`, `depth`, `task_id`, `batch_id`,
`plan_task`, `retry_of`, `takeover_of`, `route`, `ran_route`, `usage`, ...). Pipeline: `Pipeline`, `Stage`,
`Dispatch`, `RepairLoop`. Contract: `contract.Contract{id, parent, scope, owner, terms, limits, records, result,
handback, holders, children, state}`. Hand-back: `wire.Handback{status, summary, unfixed, tests, method, changes,
subtree_index}` with a generated JSON Schema. Envelope: `wire.Envelope` (about 40 fields), `Hop`, `Usage`,
`Transport`; stream `wire.Event`. Review: `reviewFile` ledger, `reviewRound`, `reviewerRun`, `roundFinding`. Lane:
`lane.Meta`, `train.QueueItem`, `train.Outcome`, `refs.EjectionReceipt`. Coordination: `worktree.Message`, `Claim`,
`Notice`, `Ask`, `Failure`.

**Id formats.** Dispatch `20261204T070116.130-gemini`; batch `batch-<stamp>-<6hex>`; loop `loop-<stamp>-<6hex>`;
review `review-<stamp>-<6hex>`; finding `<reviewer>-<round>-<n>`; contract id = owner's dispatch id; plan task
`Phase N.M[a]`, `N.M[a]`, `R3`, `D2`, or positional `#N` (renumbers on any edit); wave leaf `W.k`, also
`<slug>-W.k` as task id and lane name; plan lane `lane-<N.M>`; partition task `1.k` / `2.j`; land-queue ref
`refs/land-queue/<target>/<ns>-<lane>`; plan = file path only (no persisted plan id); wave state dir keyed by a hash
of the plan's absolute path.

**Dependencies.** `Blocked by:` on the task line, parsed by two parsers with different rules (`waves.go` holds an
unresolved token as prose; `ready.go` errors). Order computed by `partitionScheduleWith` (Kahn) into `Levels` and
`Waves`; ownership overlap forms lanes (union-find); codegraph adds indirect ordering edges; lane stacking writes
`refs/lanes/<lane>/parent`. `Pipeline.After` is declared and never read.

**Status values in use.** Dispatch record: `running`, `ok`, `error`, `partial`, `stalled`, `quota`, derived `lost`.
Wave: `passed`, `failed`, `running`, literal `stopped`. Leaf: envelope status plus `skipped`, `running`; verdict
`""`, `pending`, `ok`, `failed`. Pipeline: `passed`, `failed`, `stopped`. Contract state: `opened`, `working`,
`verified`, `closed`, `failed`; verdict `pass`, `fail`. Hand-back: `DONE`, `DONE_WITH_CONCERNS`, `NEEDS_CONTEXT`,
`BLOCKED`. Reviewer: `completed`, `not run`. Finding resolution: `fix`, `contest`, `escalate`, `techdebt`,
`dropped`. Review verdict: `SHIP`, `FIX REQUIRED`, `BLOCK`, `unjudged`. Job queue: `queued`, `running`, `done`,
`failed`. Cancel phase: `cancelling`, `signalled`, `cancelled`. Tree subagent: `running`, `finished`, `error`,
`stale`. Envelope error kind: `auth`, `rate_limit`, `transient`, `fatal`, `quota`, `timeout`, `canceled`, `usage`,
`schema`. Retry budget: `deadline`, `idle`, `output`, `context`, `tokens`, `cost`, `contract`. Fail kind:
`availability`, `quality`, `policy`, `cancelled`. Contract kind: `function`, `test-repair`, `file`, `task`; role
`owner`, `fleet`; terms `lane`, `proxy`, `leaves`, `gate`, `tests`, `handback`, `report`, `tick`, `proxy-closed`,
`landed`. Severity: `LOW`, `MEDIUM`, `HIGH`, `CRITICAL`. Tier: `fast`, `standard`, `deep`, `frontier`. Brief roles:
`implementer`, `researcher`, `plan-reviewer`, `lane-leaf`, `sub-orchestrator`. Pipeline phases 1–10: Review,
Codebase intel, Research, Plan, Refine, Dispatch, Lane gate, Land, Head test, Clean + push.

**Persisted artifacts.** Plan `plans/<repo>/YYYY-MM-DD-<slug>.md`; waves `state/harness/waves/<slug>-<hash8>/state.json`;
dispatch `state/harness/dispatch/<id>.json` + `.log` + `.events.jsonl`; contract `state/harness/contract/<id>.json`;
review ledger `state/harness/ask/reviews/<id>.json`; review verdict git ref `refs/lanes-review/<patch>`; land queue
and landed/ejected git refs; lane `lane.json`; messages `state/harness/msgs/<chat>/log.jsonl`; asks, claims,
notices, failures as JSONL; worktree ledger `memory/worktrees/<date>-<lane>.md`. Registered schema versions exist for
`dispatch-record`, `contract`, `ask-review`, `ask-loop`, `msg-log`, `asks`, `notices`; not for waves state, plan
files, `lane.json`, claims, failures or the ledger.

**Markdown carrying typed data.** Plan task line (one line of prose plus `—`-separated attributes `leaf:`, `agent:`,
`profile:`, `verify:`, `owns:`, `Blocked by`, read by about 15 regexes); agent frontmatter (`name`, `description`,
`model`, `agent`, `profile`, `effort`, `tools`, `maxTurns`); SKILL.md frontmatter (`name`, `description`,
`metadata.scope`, `metadata.paths`); brief header lines (`Agent:`, `Role:`, `Owned:`, `Mode:`, `Tier:`, `Fix:`,
`Task:`) read by regex in four packages; hand-back footer `UNFIXED:` and the `ask: ran on` receipt.

**Gaps.** One wave package has four id spellings; "Phase" means three things; success is spelled `ok`, `passed`,
`finished`, `done` and `completed` in different packages, failure `error`, `failed`, `fail`, `lost`; `cancelled` and
`canceled` both occur; collector is modelled three ways; plan, dispatch records and contracts form three hierarchies
with no shared root id; the plan template's `### Phase N` bodies are not what the wave parser reads; `Pipeline.After`,
`waves.State.Next`, `PlanPartition.Held` and `Hot` are written and not consumed.
