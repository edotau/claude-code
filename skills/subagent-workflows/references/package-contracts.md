# Package contract documentation

Use this method when the requested deliverable is package contracts, a subtree blueprint or a documentation index.
Start at the requested root. Read source, tests, build definitions and existing docs to identify components and their
boundaries. Limit writes to the requested contract, blueprint and index Markdown files within scope. If the evidence
reveals a source or test defect, report it in the hand-back. Preserve existing README content outside the requested
sections.

## Partition and ownership

Run `claude-code plan partition <repo-relative-path>...` on the evidence paths. Follow
[Scope tiers](../../../rules/harness/workflow-tree.md#scope-tiers-phase-0-classify) for mode and large-scope handling.
In direct mode the main session reads and writes inline. In swarm mode main dispatches one terminal leaf per partition:

```bash
claude-code plan partition <path>... --read-only --run "<task>" --format json   # typed wire.SubtreeIndex scan
claude-code plan partition <path>... --contract --run "<task>"                  # Owns: ./<pkg>/README.md, Context: source paths
claude-code agents brief --shape contract --name <pkg> --description "<summary>" [--write]
```

With `--contract` (and optional `--target-filename <name>`, default `README.md`), `plan partition` maps each partition's
source paths to `Context:` and assigns `Owns: ["./<pkg>/<target-filename>"]` with this reference as `Method:`, so leaves
never receive write ownership over functional source code. With `--read-only`, leaves run in `Mode: read-only review`
with the default `wire.HandbackSchema(false)` return (`prompts.md` → Handoff contract details) and decode its
`subtree_index` entries into the JSON output.

Classify a component by the interface it offers, even when it has child directories. Grouping directories describe
relationships among children. Work bottom-up. Where a partition splits a component, gather evidence from its leaves
and assign one writer to its contract. Main owns shared indexes and the root blueprint and integrates child results.
When the requested root is itself a component, combine its contract and blueprint in one document.

## Document layouts

Scaffold a component contract with `claude-code agents brief --shape contract --name <pkg>` (checked against the
`contract` row of `assets.Shapes` in `internal/assets/shape.go`; template reference:
[`docs/templates/contract.md`](../../../docs/templates/contract.md)). Merge sections into existing documents and keep
their working examples and links.

| Component section | What the reader needs |
| --- | --- |
| Overview | Responsibility, callers and the boundary where work passes to another component or external system. |
| Interface | Public entry points with their inputs, outputs and observable failure behavior. |
| Invariants | Guarantees callers can rely on, the conditions under which they hold and where they are enforced. |
| Side Effects | Observable writes, external calls and state changes, including when they occur. |
| Key Files | Source files, entry points and tests anchoring the component's contract. |
| Verification | Working directory, prerequisites and the repository's applicable build or test command. |

For a grouping or root blueprint, give the subtree's purpose and boundary, link the child contracts with a sentence
on each responsibility, trace the calls or data crossing those boundaries, and give the verification command covering
the group. Describe a shared guarantee once at the level that enforces it.

## Hand-back and verification

Use the Phase 2 Intel hand-back from [Workflow and Worktrees](../../../rules/harness/workflow-tree.md#phases) and the
`subtree_index` shape (`wire.SubtreeIndexSchema`, `internal/agent/wire/schema.go`):

```json
{
  "subtree_index": [
    {
      "path": "internal/cli",
      "summary": "Top-level CLI verb dispatch and flag parsing.",
      "interface": ["Run(args []string) int"],
      "invariants": ["Exit code is 0 on success, 1 on runtime failure, 2 on usage error."],
      "side_effects": ["Writes formatted output to stdout/stderr and dispatches child processes."],
      "key_files": ["internal/cli/plan.go", "internal/cli/plan_test.go"]
    }
  ]
}
```

Before accepting a contract, trace its public names and boundary crossings to the implementation, check each guarantee
and side effect against the relevant branch or test, and resolve each child link from the document that contains it.
Check every verification command against the actual target and working directory. Main reports which commands ran
and which were checked by inspection. Compare the task's changed paths, including new files, with the named Markdown
destinations and reconcile missing or out-of-scope edits before hand-back.
