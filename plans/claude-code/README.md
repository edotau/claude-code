# Plans

Design records for the rebuild of the harness in this directory. Start with the rulings; everything else must agree
with them.

File names are `YYYY-MM-DD-<slug>.md`. Drafts do not live here (see the last section of the rulings).

## Index

| File | What it is | Status |
| --- | --- | --- |
| [2026-12-04-rulings.md](2026-12-04-rulings.md) | Owner decisions: scope, method, design rulings, plan naming | approved |
| [2026-12-04-inventory-as-found.md](2026-12-04-inventory-as-found.md) | What the old harness holds today: types, enum values, id formats, state files | reference |
| [2026-12-04-survey-go-projects.md](2026-12-04-survey-go-projects.md) | Ranked ideas from 43 Go projects and four reference designs | reference |
| [2026-12-04-reference-noodle-brain.md](2026-12-04-reference-noodle-brain.md) | Reference notes on noodle's brain and brainmaxxing vault patterns | reference |
| [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md) | The approved 14-layer tree with ranks; goes into root `README.md` before any code | approved |
| [2026-12-04-codegraph.md](2026-12-04-codegraph.md) | The first feature: types, storage, layer rule file, commands, build order with live checks | draft |
| [2026-12-04-schema-platform-foundations.md](2026-12-04-schema-platform-foundations.md) | Rank 0–3 platform hubs (`paths`, `PLANS_DIR`, `proc`, `ansi`, `redact`), `store/vault`, schema/writer registry, slim `cmd/` binaries | draft |
| [2026-12-04-schema-orchestration.md](2026-12-04-schema-orchestration.md) | Run, order, stage, step, dispatch; the resolved route; status words; execution modes | draft |
| [2026-12-04-schema-workflows.md](2026-12-04-schema-workflows.md) | A workflow as a skill directory with one typed stage block per step | draft |
| [2026-12-04-schema-access.md](2026-12-04-schema-access.md) | Reachability, credentials, capabilities, vendor configuration, child environment | draft |
| [2026-12-04-schema-memory-hooks.md](2026-12-04-schema-memory-hooks.md) | Memory store, recall, jobs; hook inputs, decisions and records | draft |
| [2026-12-04-memory-codegraph-brain.md](2026-12-04-memory-codegraph-brain.md) | Unified graph linking `memory/` (native layout + `[[wikilinks]]`, no splitting), codegraph symbols, and hook-automated upkeep | draft |
| [2026-12-04-schema-rtk-skills-index.md](2026-12-04-schema-rtk-skills-index.md) | Shell-output rules, the exact skill and stage-block schema, scenarios, lifecycle, instruction rows and selection | draft |
| [2026-12-04-schema-proxy-router.md](2026-12-04-schema-proxy-router.md) | Routing table, model catalog, the explainable route plan, quota and slots, the neutral message model and wire codecs | draft |
| [2026-12-04-schema-usage-budgets.md](2026-12-04-schema-usage-budgets.md) | One usage value, the ledger, price rows, limits, holds, context accounting | draft |
| [2026-12-04-schema-drivers-runtime.md](2026-12-04-schema-drivers-runtime.md) | Unified `Driver` interface, per-CLI/runner contracts (`opencode serve`, `pi`, `gemini`, `copilot`), supervision, live sockets, `mods/`; abilities table (`fan_out`, `code_mode`) with one `Bind` entry point | draft |
| [2026-12-04-schema-lanes-worktrees.md](2026-12-04-schema-lanes-worktrees.md) | Worktree lanes, copy-on-write seeding, lock-free git-ref queue, Speculative Ladder Merge Train, sweep and coordination logs | draft |
| [2026-12-04-schema-review-quality.md](2026-12-04-schema-review-quality.md) | Multi-round other-family review loop, codegraph diff impact, static analyzers, benchmarks (no safety gate) | draft |
| [2026-12-04-schema-ops-cli-ui.md](2026-12-04-schema-ops-cli-ui.md) | Thin `cli`, `ops/` (`install`, `configure`, `doctor`, `statusline`, `databricks`, `vscode`, `desktop`, `remote`), `tools/{browser,pki}`, `container/` | draft |
| [2026-12-04-decisions.md](2026-12-04-decisions.md) | Master catalog merge: cross-catalog conflict resolutions, consolidated owner decisions, and F0–F11 greenfield build order | approved |
| [2026-12-04-rebuild-orchestration-handoff.md](2026-12-04-rebuild-orchestration-handoff.md) | Fresh-session orchestrator handoff: verified preflight, Databricks/Fable model rotation, zero-overlap parallel worktree & sub-worktree waves W0–W9 | approved |
| [2026-12-04-gaps-and-cutover.md](2026-12-04-gaps-and-cutover.md) | Second pass: build-time isolation from the old state, cutover and rollback, contradictions between plans, and where a measurement or a smaller first step makes the harness faster and simpler | draft |
| [2026-12-04-schema-network.md](2026-12-04-schema-network.md) | Servers, devices, pairing, phone | nice to have |

## Status words

`approved` (the owner has agreed), `draft` (designed, not yet merged with the other catalogs or approved),
`reference` (facts and research, not a proposal), `nice to have` (recorded, outside the core), `building`, `done`.

## Known gaps in the drafts

- The catalogs were written separately and disagree in places, most visibly on shared status words. The merge
  settles that; until then a catalog's own wording stands only inside that catalog.
- Each catalog cites code in the old repo at `/Users/edotau/.claude`. Those citations are reference: nothing is
  ported.
