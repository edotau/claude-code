# Documentation Index

Reference docs and templates for the `claude-code` harness.

| Document | Purpose |
| --- | --- |
| [Core Concepts](reference/core-concepts.md) | Agents, runners, `FunctionTool`/`Registry`, handlers, workflow exit loops, errors, and performance |
| [Lineage & Vocabulary](reference/lineage-and-vocabulary.md) | Upstream open-source credits (EGM, Noodle, AgenticGoKit, System One) and canonical schema/verb naming map |
| [E2E Architecture Visual](reference/harness-e2e-architecture.html) | Interactive 6-tab `#300a24` + Monokai HTML explorer covering binaries, 14 layers, mods, DAGs, runners, and `subtree_index` |
| [Setup & Agent Reference](reference/setup.md) | One-command bootstrap, all agent config paths, routing groups, proxy, themes, VS Code, and fast fixes |
| [Layer Architecture](reference/layers.md) | 14-rank downward dependency rules in `internal/assets/layers.toml` and `claude-code graph check` |
| [System One & Jev](reference/system-one.md) | Embedded Open-Jev decision primitives (`choice`/`score`/`noul`), thresholds, harness patterns, and training strategy |
| [Plan Template](templates/plan.md) | Standard shape and YAML task block schema for dated plans in `plans/<repo>/` |

Root anchors live at the repository root: [CLAUDE.md](../CLAUDE.md), [AGENTS.md](../AGENTS.md), and
[README.md](../README.md). Rules live in [rules/](../rules/manifest.json).
