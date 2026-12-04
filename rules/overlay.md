---
scope: harness
when: editing overlay keys, overlay inheritance or the launch and dispatch overlay schema
paths:
  - "internal/agent/**"
  - "internal/routing/agentconfig/**"
---
# Overlay

The one overlay key catalogue (R36) for launch and dispatch. Runner, dispatch and authoring rules: `rules/agent.md`.

`agents dispatch --overlay`, `gateway --overlay` or vault `COWORKER_OVERLAY` take one flat schema-2 JSON document (private
regular file ≤64 KiB, inline JSON or `-`). Typed unknown keys stop with a named-key error; stored unknown keys warn
and drop; invalid values stop except malformed optional caps, which use defaults. Source precedence (never merged):
`--overlay` > run `COWORKER_OVERLAY` > vault default (top level only); typed flags override inherited/stored keys, and
a typed flag differing from an explicit `--overlay` value conflicts (exit 2). Route unit: explicit `provider` and
`profile` travel together with `endpoint` (pool pick is overlay `profile: auto`; `dispatch --profile auto` and `label`
refuse it; a provider without profiles may be selected alone by flag). `providers` vault overlay `routing.modelRoutes`
(replaces the whole map) + `routing.pool` (`claude`, `native`, `hybrid`, `databricks`, `auto`) drive `agent.TierPool` /
`PickTierSlot` / `ResolveTier` (`providers.md` → Tier classifier order). Children derive by copy (`Overlay.Derive`, `HopChild`)
and inherit only `Child: yes` keys: no route or fence crosses, so an untyped child, nested or top-level, picks from
the pool and never reads
`CLAUDE_PROFILE` (owner, 2026-12-03, H1/H2/H7 landed 2026-12-04). A resolved route is always written out as a typed
overlay (`{"provider":…,"profile":…,…}`); the flag fences (`armFlags`, `confineFlags`, `checkLeave`) are gone.
Env/relaunch/replay rules: `skills/subagent-workflows/references/dispatch-policy-details.md` →
Overlay; `outputSchema`: `skills/subagent-workflows/references/prompts.md` → Handoff contract details.

The table is the only overlay key catalogue (R36). `Schema`: `both` = launch + dispatch, `dispatch` = launch drops the
key (warning only when explicitly supplied; inherited keys drop silently), `none` = rejected. `Child`: inherited
(`reset` regenerates). `Tighten`: `yes` cannot loosen on a child or fallback hop (a typed key on the same command line
replaces), `fenced` follows inherited fence, `if set` caps explicit value.

| Key | Type | Schema | Child | Tighten |
| --- | --- | --- | --- | --- |
| `schema` | `int` | both | reset | no |
| `provider`, `profile` | `string` | both | no | fenced |
| `identity` | `string` (`user`) | both | no | no |
| `account`, `endpoint` | `string` | both | no | no |
| `model`, `effort` | `string` | both | no | no |
| `fallback` | `string` | dispatch | yes | no |
| `runner` | `string` | both | yes | no |
| `host`, `remote` | `string` | both | no | no |
| `providerMode`, `set` | `map[string]string` | both | no | no |
| `unset`, `keep` | `[]string` | both | no | no |
| `tokenCommand` | `*[]string` | dispatch | no | no |
| `maxChildren`, `maxTreeTokens`, `maxDepth` | `*int` | both | yes | yes |
| `codemode` | `string` | both | yes | no |
| `fence` | `*route.Fence` | both | no | yes |
| `budgetUSD` | `*float64` | dispatch | no | if set |
| `budgetCredits` | `*int` | dispatch | no | if set |
| `codexNetwork`, `cloud` | `bool` | dispatch | no | no |
| `noTools`, `noPersist` | `*bool` | both | true only | yes |
| `tools` | `*bool` | both | false only | yes |
| `timeout` | `string` | both | yes | yes |
| `agent`, `pool`, `tier` | `string` | both | no | no |
| `agents` | `json.RawMessage` | both | no | no |
| `systemPrompt`, `appendSystemPrompt` | `string` | both | no | no |
| `outputSchema`, `debugFile`, `googleTools` | `string` | both | no | no |
| `native`, `autonomous`, `fleet`, `enableMemory` | `*bool` | both | no | no |
| `file` | `string` | both | no | no |
| `files` | `json.RawMessage` | none | no | no |

Caps take the smaller positive value; `timeout` (R12) only shortens; `budgetUSD` is Claude-only (>0), `budgetCredits`
Copilot-only (≥30); `file` is launch-config only. External agents never use Anthropic accounts or keys:
`credentials-proxy.md` → Credentials.

## Pipeline / Stage / Dispatch

- **Hierarchy:** `internal/agent/pipeline` layers typed `Pipeline` (`id`, `lane`, `baseRef`, `after`, `owns`, `overlay`,
  `stages`) → `Stage` (`id`, `skill` XOR `builtin`, `readOnly`, `overlay`, `routes` XOR `fanOut`, `onFail`) → `FanOut`
  `[]Dispatch` (`id`, `focus`, `routes`) + `OnFail *RepairLoop` (`maxRounds`, `repair`) over `agentconfig.Overlay`.
- **Route inheritance:** stage base derives via `pipeline.Overlay.Derive(stage.Overlay, HopAppend)`; each candidate in
  `routes` / `fanOut[].routes` derives via `stageEff.Derive(delta, HopFallback)` (preserving fences and caps, dropping
  stale `model` across provider switches).
- **Concurrency & isolation:** stages run sequentially inside one lane; `fanOut` requires `readOnly: true` and runs
  dispatches concurrently; `onFail` runs `repair` only on failure and re-checks up to `maxRounds` (never nested);
  pipelines run concurrently across lanes with one writer per lane and no new concurrency cap or gate (R40).
- **Run a file:** `claude-code agents dispatch <file.json> [--dry-run]` prints the run result as JSON (exit 1 when it
  did not pass); `--dry-run` prints each stage's resolved routes and runs nothing. A skill answer passes unless it
  ends with a JSON object with `status` `failed` (runs `onFail`) or `stopped`; an `onFail` stage requires that object.
- **Placement & routing keys:** stay in `agentconfig.Overlay` (`agent`, `runner`, `provider`, `profile`, `endpoint`,
  `model`, `effort`, `host`, `remote`, `cloud`, `tools`, `timeout`, `outputSchema`) — no third overlay schema (R36).
