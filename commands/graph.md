---
description: "Run claude-code graph queries for symbols, callers, blast radius, layer checks, wave splits, and README sync"
argument-hint: "<sync|stats|symbol|callers|callees|implementers|dependents|dependencies|impact|cycles|check|pkgs|view|split|overlaps|chunks|readme|query|serve> [args]"
disable-model-invocation: true
allowed-tools: Bash(claude-code graph *)
---

# /graph

```text
/graph <verb> [flags] [targets...]

  sync [--full|--syntax-only|--no-history]        incremental hash-stamped + api_hash-narrowed sync
  stats [--langs]                                 snapshot counts, typed/fallback/stale packages, languages
  symbol <name|id>... [--kind <k>]                find symbols with file and line range
  callers|callees <sym>... [--depth N]            call graph (--side-effects filters stdlib I/O)
  implementers <iface|type>...                    local interface and type satisfaction
  dependents|dependencies <target>... [--depth N] package/file import and Markdown reference graph
  impact <target>... | --diff <rev> [--depth N]   blast radius (structural, semantic, 1-hop co-change)
  cycles [--level package|dir|layer|symbol]       cycle detection
  check [--rules <file|->] [--waived]             report-only layer, shape, blank-import, and Go cap check
  view [--level layer|dir|package|level]          roll-up view (text|json|mermaid|dot)
  split [path]... [--by layer|level|dir]          disjoint wave-ordered work parts (intra_wave_edges: 0)
  overlaps --tasks <file|->                       indirect overlaps across task ownership lists
  chunks [path]... [--target-lines N]             dependency-ordered declaration spans
  readme [--write|--check]                        regenerate or check README.md structure block
```

Launcher only (`rules/codegraph.md`). Empty `$ARGUMENTS` or `help` prints the block above and stops. Otherwise run
`claude-code graph` with `$ARGUMENTS` as literal CLI arguments and report the output verbatim.
