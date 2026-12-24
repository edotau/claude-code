---
scope: harness
paths:
  - internal/assets/layers.toml
  - layers.toml
  - internal/core/graph/**
  - internal/tools/codegraph/**
  - internal/proxy/daemon/graph.go
  - internal/cli/graph.go
  - internal/cli/backend.go
  - docs/reference/layers.md
  - internal/bank/**
  - internal/dbsqlx/**
  - internal/core/memo/**
  - internal/hooks/remember/**
  - internal/cli/memory.go
  - memory/**
---

# Memory and Codegraph

## Codegraph

`claude-code graph` indexes the repository and answers structure questions; ask it before naming, moving or
splitting code. Every verb, tiers and surfaces: [docs/reference/codegraph.md](../docs/reference/codegraph.md).

| Need | Verb |
| --- | --- |
| Where a symbol is declared | `graph symbol <name>` |
| Enclosing function/method body + direct callers | `graph slice [<target>...] [--grep <pat>]` |
| Who calls it, what it calls | `graph callers\|callees <sym>` |
| Who imports a package or file | `graph dependents\|dependencies <target>` |
| What a change reaches | `graph impact <target>... \| --diff <rev>` |
| Disjoint parts for parallel lanes | `graph split [path]... [--by layer\|level\|dir]` |
| Layer and quality findings | `graph check` (report-only; exit 0 unless `--exit-code`) |

- Match tiers, strongest first: `exact` > `extracted` > `inferred` > `ambiguous`; queries default to `inferred`.
- `graph impact` ends with one `also verify <name>` row per `[[surface]]` in `layers.toml` the change reaches: a
  consumer imports cannot show. Check its files, run its commands, and add a row with any new consumer of that kind.
- Every `[[allow]]` waiver in `layers.toml` needs a `reason`; an unused one is reported as `stale_waiver`.

## Memory

One shared bank at `<config dir>/memory` holds every workspace's notes; `hooks/remember` indexes, recalls and
consolidates it, so no command has to be run. Store, hook steps and flags:
[docs/reference/memory.md](../docs/reference/memory.md).

| Folder or file | Holds |
| --- | --- |
| `principles/`, `codebase/` | Standing principles; package and symbol gotchas linked via `pkg:`, `file:`, `sym:` |
| `feedback/` | Owner corrections and preferences (highest recall priority) |
| `notes/`, `techdebt/` | Reference and project notes; non-blocking cleanup items |
| `reports/`, `handoffs/` | Dated reports and handoffs (`rules/documentation.md` → Homes) |
| `MEMORY.md`, `codegraph/` | Generated: never hand-edit |

- **Shape:** YAML frontmatter (`name`, `description`, `metadata.type`, `metadata.about`), then one fact per bullet;
  `docs/templates/note.md` is the shape. Link with `[[note-name]]` and `pkg:<dir>`, `file:<path>`, `sym:<pkg>.<Name>`.
- **Feedback categories:** `feedback/` notes carry `metadata.category` (`permissions-settings`, `code-design`,
  `routing-providers`, `agents-dispatch`, `worktrees-git`, `testing-verification`, `review-release`, `plans-memory`,
  `owner-workflow`, `project-specific`). Add feedback via `claude-code memory remember <text> --type feedback`
  (`--dry-run` checks target file first; matching topics append instead of adding redundant files; `--new` forces new).
- **No splitting by length (owner ruling, 2026-12-04):** one topic per file; a note is never split for its length.
- **Verbs:** `claude-code memory recall <terms> [--category C] [--graph] [--semantic]`,
  `memory remember <text> [--type T] [--category C] [--into P] [--repo R] [--global] [--new] [--dry-run] [--about kind:target]`,
  `memory update [--reflect [--apply]] [--dream]`, `memory meditate [--apply] [--promote]`,
  `memory stale`, `memory eval [--exit-code]` (scores recall against `memory/eval/recall.json`),
  `memory archive [--list|--dry-run]`; `claude-code memory -h` lists the rest.
