---
description: "Run claude-code memory verbs to reindex notes, recall scoped context via RRF, check stale citations, or write MEMORY.md"
argument-hint: "<reindex|recall|stale|index> [query...] [--repo R] [--project P] [--path P] [--write] [--format text|json]"
disable-model-invocation: true
allowed-tools: Bash(claude-code memory *)
---

# /memory

```text
/memory <subcommand> [flags] [args]

  reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]
    scan memory/ notes, update state/memory/memory.db, and refresh MEMORY.md

  recall [query...] [--repo R] [--project P] [--path P]... [--limit N] [--max-bytes N] [--include-stale] [--format text|json]
    rank notes by lexical FTS5 BM25, pkg:/file:/sym: code links, and doc_scopes

  stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]
    report broken pkg:, file:, sym:, and [[wikilink]] citations against codegraph (report-only, R40)

  index [--write] [--bank <dir>] [--db <path>] [--max-rows N] [--format text|json]
    render or atomically write the repo-sectioned memory/MEMORY.md pointer index
```

Launcher only (`rules/persistent-memory.md`; upkeep is hook-automated via `hooks/remember`). Empty `$ARGUMENTS` or `help` prints the
block above and stops. Otherwise run `claude-code memory` with `$ARGUMENTS` as literal CLI arguments and report what
the CLI printed.
