# Plan: Second pass after the catalog merge (build isolation, cutover, performance and simplicity)

Suggested slug: gaps-and-cutover

Date: 2026-12-04. Status: draft. Checked against the old repo `/Users/edotau/.claude` at `adda8132b` and this repo at
`1e0089e` (Wave 1A landed, Wave 1B running).

## Context

**What this is.** A second pass over the plans in this folder against the old harness and the landed code. It is
not a completeness check: the rebuild is an opportunity to make the harness faster and simpler, and some old
behaviour was left out on purpose (owner, 2026-12-04). It covers four things: where the new build would write into
the old harness's files (section 1), how the owner switches over and back (section 2), where two plans disagree
with a decision already made (section 4), where a measurement or a smaller first step pays (section 6), and remote
access on Tailscale (section 9). What
the plans leave out is listed once in section 3 and left out.

**How it was done.** Each old package, top-level verb, hook module and global flag was searched for across
the plans; every term with few or no mentions was opened and read. The landed code under `internal/platform/paths`
and the root `Makefile` were read directly. Counts and citations below are from that pass.

**Out of scope.** The safety gate (ruled out; no design work). Tests. Any change to the approved 14 layers. Finding
a home for old behaviour the plans leave out.

## 1. Act now: the new build shares the old harness's locations

The old harness is orchestrating this build on the same machine. Four places where the new binary would write into
the old harness's files. None has happened yet.

| # | What | Evidence | Consequence if left | Resolution |
| --- | --- | --- | --- | --- |
| 1.1 | State root | `paths.StateDir()` is `ConfigDir()/state`, and `ConfigDir()` is `CLAUDE_CONFIG_DIR` or `~/.claude` (`internal/platform/paths/roots.go`, `vendors.go:10`). `~/.claude` is the old repo; its `state/` holds `vault.db` (bbolt, schema 8) and `memory.db` (version 9) | The Wave 2 live gate (`vault init/set/get/rotate-key`) and the Wave 4 gate (`memory reindex`) open or create files beside the old harness's vault and memory database | Every live check runs the new binary as `CLAUDE_CONFIG_DIR=/Users/edotau/claude-code ./bin/claude-code …`, set on that one command and never exported in the session (the old `claude-code` reads the same variable). State then lands in `<repo>/state/`, which `.gitignore` and the directory structure already declare. No code change |
| 1.2 | `make install` | The `install` target writes `bin/claude-code` to `~/.local/bin/claude-code`. That path is today a symlink to `/Users/edotau/.claude/bin/claude-code`, the binary the orchestrator calls for `worktree`, `agents dispatch` and `gateway` | The name `claude-code` starts resolving to a binary that has only `graph` | Until cutover (section 2) nothing is installed outside the repo: live checks call `./bin/claude-code`; `INSTALL_DIR` defaults to `$(CURDIR)/bin`. Root owns the `Makefile` edit |
| 1.3 | Vault root key in the OS keyring | [2026-12-04-schema-platform-foundations.md](2026-12-04-schema-platform-foundations.md) §2.3 stores the minted root key "in OS keyring" and names no item. The old vault keeps its key pointer under a keyring account (`/Users/edotau/.claude/internal/platform/vault/key.go:43`). `HARNESS_VAULT_KEY` is read first by both | A shared item name lets `vault init` replace the old vault's key pointer; a set `HARNESS_VAULT_KEY` seals the new vault with the old root key | The keyring item name contains the new vault's `vault_id` (already an HKDF input), so two vaults never share an item. The Wave 2 vault gate runs with `HARNESS_VAULT_KEY` unset and against a state root from 1.1 |
| 1.4 | Daemons and login items | `ops/install` manages LaunchAgents ([2026-12-04-schema-ops-cli-ui.md](2026-12-04-schema-ops-cli-ui.md) §3.1); the proxy binds `127.0.0.1:18765`, else a free port when another process holds it | A LaunchAgent with the old label replaces the old one; two proxies run side by side on different ports (harmless) | No LaunchAgent is installed before cutover; `ops/install` gains the install only as part of section 2 |

**The old harness's rules apply to this repo while it drives the build.** Lanes `w1b-*` under
`~/worktrees/claude-code/` come from the old `worktree create`. Commit `2a5b323` ("Add filesystem, path, and process
platform primitives") has no Conventional type, so it did not go through the old `worktree commit`. This is
recorded, not changed: the handoff's rule stands that the old harness drives every wave and the new binary is used
for `graph check` only.

## 2. Cutover and rollback (proposed Feature 12)

No plan says how the owner starts using the new harness, how the old one is kept usable, or what is read from the
old state. The rulings leave state import "decided per feature"; this section collects those decisions in one
place. Nothing here is a gate: each step is a command and an observation.

### 2.1 Where the new harness lives

In the old harness the repo, Claude Code's config directory and the state root are one directory (`~/.claude`). The
new repo is `/Users/edotau/claude-code`, and Claude Code loads `agents/`, `rules/`, `skills/`, `commands/` and
`settings.json` from its config directory. See D1.

### 2.2 What is read from the old state

| Old state | New home | How | Proposed |
| --- | --- | --- | --- |
| Vault secrets | `store/vault` `secrets` | `vault import --from /Users/edotau/.claude/state/vault.db` (planned, explicit) | Import by name |
| Vault overlay `providers` | `overlay.providers` | same verb | Import. Databricks rows exist only in the overlay, so without it there is no Databricks route. It also carries the owner's `local` row with `disabled: true` (see section 3) |
| Vault overlay `agent-records` | `overlay.agent-records` | same verb | Import: the per-agent pins (`claude` on `ultra`, `codex` on `prod` with `databricks-gpt-6-astra`, and the others) |
| Vault `env` pins | `env` | same verb | Import: `AGENT_ERROR_FALLBACK=none`, `JEV_SERVE`, `WORKTREE_MODE`, and the rest listed by `claude-code vault ls env` |
| Memory notes (`~/.claude/memory`, its own git repo) | top-level `memory/` | `git clone` of the bank, then `memory reindex` | See D2 |
| `state/memory.db` (version 9) | `state/memory/memory.db` (version 1) | `memory import` (planned, [2026-12-04-schema-memory-hooks.md](2026-12-04-schema-memory-hooks.md)) | Rebuilt by `memory reindex` from the notes; import only what the notes do not hold |
| Old plans (`~/.claude/plans/claude-code/`) | none | none | Not moved (ruled: plans for the old code stay there) |
| Dispatch records, review ledgers, wave state, claims, asks, failures | none | none | Not imported; the new tree starts empty and the old binary still reads the old files |
| Usage history | `store/ledger` | `usage sync` reads vendor transcripts (`observe/usageimport`) | No ledger import. The Feature 10 check "`usage --cost` matches baseline totals" means totals derived from transcripts, since the old proxy ledger is not read |
| Served-model cache, quota state | caches | `doctor --refresh` | Rebuilt |
| Claude Code's own files (`settings.json`, `.claude.json`, `projects/`, `plugins/`) | the config directory chosen in D1 | copy by the owner's command | Listed in D1 |

### 2.3 Switch and rollback

1. Run the import rows above with the new binary called by path.
2. Stop the old proxy (`claude-code gateway proxy --stop`). The Jev server and Magnitude are separate processes and
   stay as they are.
3. Repoint `~/.local/bin/claude-code` at the new `bin/claude-code`; install `.hookd` and `.rtkwrap` beside it.
4. Apply D1 (the launcher sets the config directory). `settings.json` in a config directory that has none is
   seeded; an existing one is never written (hard rule 1), so the owner edits the hook command paths, which today
   read `$HOME/.claude/bin/.hookd <Event>`.
5. Install the LaunchAgents. Run `claude-code doctor`.

Rollback is steps 3 and 4 reversed and the old proxy started again. The old repo and its state are never modified
by the switch. Removing the old repo is deleting owner data and waits for the owner.

## 3. Left out of the plans, and treated as intentional

Owner, 2026-12-04: the rebuild is "an opportunity to consider optimizing performance and simplicity and not to make
sure we have everything"; "there are scattered items that were omitted on purpose." So nothing in this section gets
a home, a lane or a task. Each absence is named once with what stops working without it, so one left out by
accident can be asked for by name.

| In the old harness, in no build wave | Without it |
| --- | --- |
| Hook modules `msg-inbox`, `msg-inbox-start`; the open-asks list and failures broadcast added to each prompt | A live session sees a message, an ask or a failure only when it runs `agents msg` or `failures` itself |
| Hook modules `format-stop`, `review-simplicity`, `review-handback`, `review-grep-exit`, `review-notified`, `review-decide` | No automatic Markdown formatting at Stop and no advisory review notes; `agents format` and `review loop` are run by hand |
| Hook modules `worktree-create`, `worktree-remove`, `worktree-busy`, `worktree-fixnow`, `worktree-clean-end`, `lane-land`, `dispatch-failure`, `dispatch-workflow`, `bash-timeout`, `paths-resolve`, `web-tavily`, the four `codex-*` | Each adds a note or rewrites an input on its event; I found no planned feature that reads their output |
| `tailscale` verb (exit nodes, subnets, auth keys) | The `tailscale` CLI is used directly (section 9) |
| `gateway jev` job verbs | Jev is trained and served by its own script and login item; the harness only calls the running server |
| `anthropic science` launcher | `claude-science` is started by hand |
| `agents brief`, `agents format`, `agents lint`, `agents label`, `agents inspect`; `plan partition`, `plan status`, `plan tick` | Absent from the verb table; three of them are still cited by other catalogs (section 4) |
| VS Code extensions `vscode/databricks-models`, `vscode/agents-view` | No model picker inside VS Code; `ops/vscode` has no extension to sync (section 4) |

Every hook module left out is one fewer call on its event (section 6, S1).

**Facts the import needs, checked on the live system 2026-12-04.** The `magnitude`/`local` row is `disabled: true`
with no `last_resort` (`claude-code doctor`: `local: down (no last-resort row)`), `AGENT_ERROR_FALLBACK` is `none`,
and no agent record points at `local`. These live in the vault overlay and env, not in code. The old built-in row
has `last_resort: true`, so a tree that copies the built-in default has the local hop on until the overlay is
imported (D3). Jev stays on by the owner's choice; the default classifier order stays `[jev, fast]`.

## 4. Text that contradicts a decision already made

Fix each in the named file's next edit pass. Where a catalog describes something the approved layout leaves out,
the layout wins and the catalog's text is removed.

| File | Text | Decision it contradicts |
| --- | --- | --- |
| `schema-lanes-worktrees` §3 step 5 | "append lane ledger entry to `memory/worktrees/` (if enabled)" | D2 in the same file and M7: receipts are git refs plus `landed-YYYYMM.jsonl` |
| `schema-lanes-worktrees` §3 step 1 | land "checks `refs/lanes-review/<patch>`" | The old harness stopped requiring a review verdict at land in `c68c96119` (2026-12-04) |
| `schema-review-quality` title and §1 | "safety hooks"; a `hooks/safety` row; a `hooks/quality` row | The safety ruling; the approved layout lists seven hook modules and `quality` is not one |
| `schema-drivers-runtime` §1, §3, §4 | rank 8 packages named `run/exec`, `run/live`, `run/contract`, `run/tree` (10 places) | `layers.toml` and the decisions name the layer `dispatch` |
| `schema-ops-cli-ui` §1 to §3 | `tool/web`, `tool/browser`, `tool/pki`; a `net` layer; "extension state" under `ops/vscode` | `layers.toml`: `tools/`; `net` was renamed `pair`; no extension source is in the tree |
| `schema-rtk-skills-index`, `schema-review-quality` | cite `agents brief --shape skill` and `agents format` | The verb table has neither |
| `decisions`, `memory-codegraph-brain` headers | "Status: draft (listed … under 'Still to come')" | `plans/README.md` lists `decisions` as approved |
| `internal/core/graph/ids.go` (landed) | a file named `ids.go` beside the sibling package `core/ids` | Handoff ruling 3: no file named after a sibling package |

## 5. The reference moved

The access and the memory and hooks catalogs cite the old repo at `c2aa14027`; the proxy and router catalog at
`6b3960350`; five catalogs cite "codegraph audit" with no commit. The old repo is at `adda8132b`, and it gained the
typed model inventory, host-keyed caches and one JSON row for every model list after `c2aa14027` (`c5d0ad55d`,
`bbe411fbc`, `c19cd497b`, `808a43f9f`). The simple answer is to stop following it: see D4.

The five short catalogs (platform foundations, drivers and runtime, lanes, review, ops; 7 to 12 KB each against 87
to 124 KB for the rest) are left short. A field is specified when its wave needs it. The one number they lack that
matters is driver reliability, which S5 supplies as a live count.

## 6. Performance and simplicity

Each item names what was observed, the change, and the number that shows whether it worked. None adds a gate; every
number is a report.

**S1. Hook cost is set by how many modules run per event.** The old harness declares 45 hook modules in 12 groups
and spawns `.hookd` once per event. Its own notices in this session: `hook p95 dispatch-effort: 34.685 -> 56.435
ms`, `docs-placement (Bash): 2.763 -> 7.078 ms`. The approved layout has seven modules. Change: a module joins an
event with its measured p95 beside it; Wave 7's live check times `.hookd <Event>` on one recorded payload per event
and prints the old binary's time on the same payload. The size cap (27 MiB) is looser than the old binary (21.6
MiB), so the build prints the actual size each wave. Number: p95 per event, new against old.

**S2. Text added to each prompt is a cost paid on every turn.** In this session the old prompt hook added 13 rule
sections over 8 prompts, plus memory recall, an open-asks block and a dispatch-label block, and attached two whole
rule files when one plan file was read. Change: `hooks/guide` and `hooks/remember` share one byte budget per prompt,
and each added section is logged with its match score. Number: bytes added per prompt, p50 and p95, from
`observe/telemetry`.

**S3. The shell wrapper's quality signal is how often it is bypassed.** More than 20 of my shell calls in this
session needed `rtk bypass` because the summary dropped lines the command had selected (a task list cut to "+26
more", matches cut at 300 characters). Change in `tools/shellwrap`: a command that selects lines by a pattern the
caller wrote (`grep -n`, `sed -n`, `git log --format`) passes through uncut up to a size; each bypass is counted.
Number: bypasses per 100 shell calls.

**S4. Build the one-hop route first.** The owner's settings today are `AGENT_ERROR_FALLBACK=none`, the local row
off, and typed models that never swap. The 7-day audit shows 5 `router_fallback` events against 1,514
service-principal token mints (my rough count of Databricks launches). The proxy and router catalog specifies six
hop roles (`lead`, `pin`, `sibling`, `agent`, `overflow`, `local`), ladders and three score weights. The old
`claude-code gateway --task <text>` with no `--agent` printed `no agent passes the gates` with no reason, while each
agent passed when named and a real dispatch routed by rotation. Change: `pick.Plan` step 1 returns one resolved hop
(the asked agent's pin, or the tier rotation) and always a reason when it returns none; the preview verb calls the
same entry a dispatch does. Step 2 (the other five roles, ladders, weights) is built when a setting other than
`none` is wanted. Number: lines in `provider/routing/pick`; preview and dispatch agree on 20 sampled tasks. See P1.

**S5. Build runners in the order they are used, each with a success count.** On record: `pi` 110 of 110, `gemini`
CLI 20%, standalone `opencode` 25%. The handoff's own leaves run on `pi` and the `codex` CLI only. The decisions
list five runners (`cli`, `pi`, `serve`, `sdk`, `http`). Change: Wave 5 builds `pi` and `cli` for claude and codex
first, then `serve`, then `sdk` and `http`; each runner's live check is successes out of 20 real dispatches, kept
as the baseline for that runner. Number: that count. See P2.

**S6. Reviewer completion is unknown today.** `agents tree` on 2026-12-04 lists 9 child dispatches under two idle
sessions; 8 are `lost`, all reviewer or background-update runs. The cause was not investigated. `ReviewerStatus`
(`judged`, `not_run`) already records what is needed. Number: judged reviewers out of launched, per round.

**S7. Size as a report.** The old tree is 140 packages and 323,816 non-test lines. Change: after each wave `graph
stats` prints non-test lines per layer beside the old cluster's count from the catalogs' own tables. Number: that
pair, per layer.

**S8. `core/servers` holds only what Features 0 to 10 bind (done, lane `w2a-core-base`).** The pairing, ssh and
egress kinds, links, auth methods, the machine identity and the address-class enums from the network catalog are
left for Feature 11. 412 lines became 268.

## 7. Decisions

Items marked *(default ready)* proceed if the owner is idle. The others change data layout or scope and wait.

- [ ] **D1 — Where the new harness lives at cutover.** Today the repo and Claude Code's config directory are one
  directory. (a) The launcher sets `CLAUDE_CONFIG_DIR=/Users/edotau/claude-code`: the end state matches today (repo
  = config directory), rollback is unsetting one variable, and it is what `paths.ConfigDir()` already reads; Claude
  Code's own files (`settings.json`, `.claude.json`, `projects/`, `plugins/`) are copied across by the owner, and
  whether its login carries over is not checked. (b) Rename `~/.claude` aside and move the new checkout to
  `~/.claude`: same end state, no variable, but one step replaces everything. (c) Keep `~/.claude` as the config
  directory and link the new `agents/`, `rules/`, `skills/`, `commands/` into it: no copy, but the links land in
  the old repo's tracked directories. Recommended: (a). Answer: —
- [ ] **D2 — Memory at first start.** (a) `git clone` the existing bank (`~/.claude/memory`) into the new
  `memory/`: about 300 notes with their history; the old bank stays untouched; `memory reindex` builds the
  database. (b) Start empty. Recommended: (a); the notes already use the native frontmatter the ruling asks for.
  Answer: —
- [ ] **D3 — The local last hop before the overlay is imported.** Import the `providers` overlay and the env pins
  before the first dispatch live check (Wave 5); built-in defaults stay as the old file has them. *(default ready)*
  Answer: —
- [ ] **D4 — Freeze the reference.** Name `adda8132b` in the rulings as the old-repo reference; changes to the old
  repo after it are not followed. *(default ready)* Answer: —
- [ ] **P1 — Routing in two steps (S4).** Today the old router always builds the full candidate ladder. Change:
  step 1 is one hop and a reason; step 2 waits until a fallback setting other than `none` is wanted. For: the
  smallest thing that serves the current settings, and the preview can no longer disagree with dispatch. Against:
  with step 2 unbuilt, `--fallback agents|all` and the overflow hop do not exist. Recommended: yes. Answer: —
- [ ] **P2 — Runner order with success counts (S5).** Order only; no runner is dropped. *(default ready)* Answer: —
- [x] **R1 — Remote access.** **Settled (owner, 2026-12-04):** Tailscale is the primary engine; running on another
  machine and reaching Databricks through another machine are both in the core ("it's good to have both"). Design
  in section 9.

## 8. Tasks

- [ ] 1.1 Live checks set `CLAUDE_CONFIG_DIR` on the command; state under `<repo>/state` — Root, handoff live checks
- [ ] 1.2 `make install` writes nothing outside the repo before cutover — Root, `Makefile`
- [ ] 1.3 Keyring item name carries `vault_id`; vault check runs with `HARNESS_VAULT_KEY` unset — `w2b-vault`
- [ ] 2 Cutover: import rows, switch, rollback, as Feature 12 after Wave 8 — after D1, D2
- [ ] 4 Edit pass over the eight contradictions
- [ ] S1 Per-event `.hookd` timing, new against old, in the Wave 7 live check
- [ ] S2 One byte budget per prompt; bytes added reported by `observe/telemetry`
- [ ] S3 Pattern-selected output passes uncut; bypass count recorded — `tools/shellwrap`
- [ ] S4 `pick.Plan` step 1 with a reason on an empty plan — after P1
- [ ] S5 Runner order and 20-dispatch counts in the Wave 5 live check
- [ ] S7 `graph stats` prints lines per layer beside the old count
- [ ] 9 `ops/remote`: run on a machine and the egress tunnel, over ssh on the tailnet — Wave 8, lane `w8a-ops-editors`

## 9. Remote access, with Tailscale as the engine

Owner, 2026-12-04: Tailscale is to be "the primary engine" for remote access, and on the two capabilities below,
"it's good to have both." Both are in the core, in `ops/remote` (Feature 10). Pairing, devices and the phone view
stay nice to have (Feature 11).

| Capability | Flag | What it does |
| --- | --- | --- |
| Run on a machine | `--host <machine>` | Runs a harness command or a dispatch on another tailnet machine and streams its output back |
| Leave through a machine | `--remote <machine>` | One process reaches Databricks through another tailnet machine; the login browser opens there |

How each piece is carried, and what that makes unnecessary:

| Piece | With Tailscale | Not built |
| --- | --- | --- |
| Which machines exist | MagicDNS names from `tailscale status --json`, read through the installed binary | A host registry, ssh-config discovery, automatic host resolution |
| Transport | `ssh <MagicDNS name>`: Tailscale SSH where the target has it on, the ordinary `sshd` over the tailnet otherwise | Key handling and connection-sharing setup of our own |
| Run on a machine | One function in `ops/remote` that runs an argv on a target and returns its streams; a remote dispatch is the same verb on the far harness | A second framing protocol |
| Attach to a session | tmux through that same function | — |
| Leave through a machine | `ssh -N -D 127.0.0.1:<free port>` to the machine, for that one process, recorded as a `ServerRuntime` of kind `egress`. When that machine is already this node's active exit node, no tunnel is opened | Exit-node, subnet-route or app-connector changes made by the harness |
| Tailnet management | The `tailscale` CLI, run by the owner | The old `tailscale` verb and its admin-API client (4,055 lines) |

Two things are deliberately not used. The harness never changes tailnet routing: the note of 2026-11-11 records a
public-IP route that looped through the home gateway and took Databricks down. And no tailnet node is embedded in
the Go binary (`tsnet`): every process would become its own node, and the network catalog already flags the size.

Types are in `core/servers` (lane `w2a-core-base`, commit `18609ae`): `KindEgress`, `LinkSSH`, `ProtoSOCKS5`,
`AuthSSHD`, `TargetKind` (`local`, `ssh`), `EgressPath`.

Found on the tailnet, 2026-12-04: five machines online; Tailscale SSH is off on `erics-mac-studio`. Whether the
macOS app can serve Tailscale SSH was not checked; a Mac target uses its ordinary `sshd` either way.

Live checks: `claude-code --host <linux machine> paths plans` prints that machine's paths; with `--remote
<machine>`, a request to an address-echo service returns that machine's public address and one without the flag
returns this one's; `doctor` prints, per tailnet machine, whether ssh answers.

## Verification

```bash
cd /Users/edotau/claude-code
CLAUDE_CONFIG_DIR=/Users/edotau/claude-code ./bin/claude-code paths plans     # prints <repo>/plans and <repo>/state/drafts
ls -l ~/.local/bin/claude-code                                                # still the link to the old binary before cutover
ls /Users/edotau/.claude/state/vault.db /Users/edotau/claude-code/state/      # two separate stores
grep -n "hooks/safety\|hooks/quality\|memory/worktrees\|run/exec\|tool/web" plans/2026-12-04-schema-*.md   # empty after the edit pass
```
