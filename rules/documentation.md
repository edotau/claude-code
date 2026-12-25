---
scope: harness
paths:
  - "docs/**"
  - "plans/**"
  - "CLAUDE.md"
  - "AGENTS.md"
  - "README.md"
  - "internal/hooks/quality/**"
---

# Documentation Placement

Where each kind of document goes. How to write it: `rules/quality.md` → Writing (one source; not repeated here).

## Homes

| Kind | Home | Notes |
| --- | --- | --- |
| Plan | Plans directory (`claude-code paths plans`), `YYYY-MM-DD-<slug>.md` | Listed in its `README.md` |
| Plan draft | `plans/<repo>/drafts/` (`claude-code paths plans`) | Plan-mode and design-leaf drafts |
| Report | `memory/reports/YYYY-MM-DD-<name>.md` | Review, audit or research output |
| Handoff | `plans/<repo>/handoffs/YYYY-MM-DD-<topic>.md` | Session or compaction handoff; older `memory/handoffs/` files stay, unmigrated |
| Topic note | `memory/<type>/<name>.md` with frontmatter | Layout and format: `rules/memory-graph.md` |
| Reference | `docs/reference/<topic>.md` | Stable facts a reader looks up (`docs/reference/layers.md`) |
| Template | `docs/templates/<kind>.md` | Shapes to copy; all but `plan.md` are generated (see below) |
| Root anchor | `README.md`, `CLAUDE.md`, `AGENTS.md` | Repository root only |

## Plans and drafts are filed by repository

- One resolver (`internal/platform/paths.ResolvePlans`) answers for every consumer: CLI verbs, hooks and launchers.
- Defaults are per repository name: plans in `<config dir>/plans/<repo name>/`, drafts in its `drafts/` folder and
  handoffs in its `handoffs/` folder (`PlansPaths.Drafts`, `PlansPaths.Handoffs`). The name is origin's repository
  name, else the main checkout's folder (`paths.RepoName`), so every linked worktree of one repository files into the
  same folder.
- Order: `--plans-dir` / `--drafts-dir` flag, then `PLANS_DIR` / `PLAN_DRAFTS_DIR` in the process environment, then
  the same names in the vault environment, then the defaults. A relative override resolves against the repository root.
  The handoffs folder follows the plans directory, so a `PLANS_DIR` override carries handoffs with it.
- `<config dir>/plans/` is its own local git repo (`make install` creates it). The daemon settles it and shadows it
  as a bundle one way to the archive remotes; it is never pushed (`docs/reference/memory.md` → Bank Sharing).
- A session resolves both once at launch; a changed variable applies to sessions started afterwards.
- A file enters the plans directory only under its final dated name. Design leaves write drafts, never plans.
- A draft starts with `claude-code plan new` and is written by stage against `claude-code plan check`
  (`docs/reference/workflow.md` → Writing a Plan).
- A plan passes `mdsmith check` (by name on `PATH`) before it is handed over: each task's fenced `yaml` block (read by
  `claude-code plan ready|tick`) has a blank line before and after it, and no section is left empty.
- `claude-code plan lint` and `make docs WHAT=plan` list misnamed files and index rows with no file; both print and exit
  0. The `quality` hook module reports the same after a Write or Edit (`docs/reference/hooks.md`).

```bash
claude-code paths plans [--plans-dir <dir>] [--drafts-dir <dir>] [--root <dir>] [--format text|json]
claude-code plan lint [--plans-dir D] [--root R] [--format text|json]
claude-code plan new <slug> --title "<title>" [--drafts-dir D]    # dated draft from docs/templates/plan.md
claude-code plan check <draft> [--format text|json]               # stage, findings, next; prints and exits 0
```

## Templates are generated

`claude-code index templates --write` (run by `make generate`) renders `docs/templates/{handback,handoff,note,brief,
report}.md` and their `README.md` index from the Go values the harness uses at run time (`internal/ops/templates`);
edit the Go source, never the file. `claude-code index templates --check` lists drift and exits 0. `plan.md` is the
one hand-written template. The guidance index reads `docs/templates/*.md` (`rules/manifest.json` `sources`), so a
template is injected when a task writes or dispatches its shape.

`claude-code index relays --write` renders the four forwarding wrappers `agents/{codex,copilot,gemini,opencode}.md` from
`vendorcfg.Relays`, so every relay carries the same prompt; the same text stands in for `agents/claude.md` on the other
hosts. Edit the Go source, never the files.

`claude-code index scan --write` renders `docs/reference/scan.md` the same way, from
`internal/assets/settings/deny.json` and the config directory's `settings.json`; `--check` lists drift and exits 0.

## Memory bank documents

Reports and notes live in the one shared `memory/` bank under the config directory (`internal/bank`), not in a project
repository, so they never enter a project's commits. Handoffs live under `plans/<repo>/handoffs/` in the plans repo;
the bank indexes them in place as its second root, and older `memory/handoffs/` files stay where they are
(`docs/reference/memory.md` → Handoff lifecycle). `MEMORY.md` is generated (`claude-code memory index --write`);
never hand-edit it.

## Root anchors

- `CLAUDE.md` is a short index: vocabulary, hard rules, commands. It points at `rules/`, skills and plans and never
  copies a rule body. `AGENTS.md` sends other agents to `CLAUDE.md`.
- `README.md` stays short: setup, an overview and links. The generated package tree and layer graph live in
  `docs/reference/layers.md`; `make docs WHAT=structure FIX=1` regenerates them and `make docs WHAT=structure` reports
  drift.
- Change a root anchor in the same commit as the behaviour it describes.

## Naming new things

Owner, 2026-12-14. Before naming anything new (file, package, type, constant, verb, flag, environment variable, id
shape, state path), find the scheme that already covers it and use or extend that scheme:

- **Look first:** [docs/reference/lineage-and-vocabulary.md](../docs/reference/lineage-and-vocabulary.md),
  `claude-code graph symbol <name>`, `claude-code vault ls env`, `claude-code -h`, and the enum's own package.
- **Enum values** take their type's stem (`Link*`, `Lease*`, `Proc*` for `servers.ProcKind`).
- **Environment variables** the harness sets or reads use `CLAUDE_CODE_`; check the vendor CLI does not already read
  the exact name.
- **Ids name no agent, runner, provider or vendor;** those are typed fields (`coworker:<tag>`, plain model ids).
- **Owner's names stand:** an agent never brings back a term the owner renamed, even when older docs still use it; a
  retired word the owner suggests is used without pushback (`rules/standing-requirements.md` 13).
- State the scheme you reused or extended in the plan and the hand-back.

## Naming and links

- Lowercase words joined by hyphens; one topic per file. Exceptions: root anchors, `SKILL.md`, agent files under
  `agents/`, and the memory bank's fixed file names.
- Use relative links inside the repository. A moved or renamed file means fixing every link to it in the same commit.
- A new rule under `rules/` gets one entry in `rules/manifest.json`; `claude-code index build` rebuilds the index.
