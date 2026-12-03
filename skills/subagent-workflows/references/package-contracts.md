# Package contract documentation

Single canonical reference for package contracts, subtree blueprints, scouting order and `subtree_index` verification.
Start at the requested root. Limit writes to the requested contract, blueprint and index Markdown files within scope.
If evidence reveals a source or test defect, report it in the hand-back. Preserve existing human `Overview` and custom
sections outside generated contract sections (Correction Policy).

## Partition, discovery and scouting

Run `claude-code plan partition <repo-relative-path>...` on the scope paths. Go runs multi-language discovery (Systems,
Managed, Scripting, Web/Mobile, Schemas/IDLs, Infra; skipping symlinks, dotfiles, `vendor`, `node_modules`, `dist`,
`build`, `venv`, `third_party`, `__pycache__` and test-only dirs) and codegraph-aware partitioning (collapsing non-code
subdirs, isolating Wave-1 hubs, chunks ≤ 15 packages; `--by-dir` restores depth-only splitting; see
[Scope tiers](../../../rules/workflow-tree.md#scope-tiers-phase-0-classify)):

```bash
claude-code plan partition <path>... --read-only --run "<task>" --format json   # typed wire.SubtreeIndex scan
claude-code plan partition <path>... --contract --run "<task>"                  # leaf contracts + Go rollup + VerifyContracts
claude-code agents brief --shape contract --name <pkg> --description "<summary>" [--write]
```

- **With `--contract --run`** (optional `--target-filename <name>`, default `README.md`), Go maps each partition's
  source paths to `Context:`, assigns disjoint `<dir>/<target-filename>` ownership (expanding combined remainder
  partitions by directory so they never collide with the root blueprint), runs leaves bottom-up (`PostOrderSpecs`) with
  upward `## Index` propagation, rolls up intermediate and root blueprints via `assets.RenderSubtreeContractAt`
  (manifest-detected verification command: `bazel test`, `rtk go test`, `cargo test`, `rtk pnpm test`, `npm test`,
  `pytest`, `rtk dotnet test`), and runs `waves.VerifyContracts` automatically.
- **With `--read-only`**, leaves run in `Mode: read-only review` with `wire.HandbackSchema(false)` and return merged
  `subtree_index` entries in JSON without writing files.
- **Scouting tools (low-token, multi-language):** prefer `rtk tree`, `rtk ls`, `rtk deps`, `rtk smart`,
  `rtk json --keys-only`, `rtk read`, `claude-code agents find --def`, and `coworker` (Pi code mode) for read-heavy
  multi-file fan-out.
- **Read order and chunking:** list top-level symbols first, then read non-test files > 1,500 lines in chunks cut at
  top-level definition boundaries: (1) contracts, schemas and manifests (`.proto`, `.graphql`, `.sql` DDL, `.h`/`.hpp`,
  `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`, `BUILD`, `*.csproj`), (2) entry points then source files
  alphabetically, (3) configs ≤ 200 lines, (4) skip test files (`*_test.*`, `*Test.*`, `test_*.*`, `*.spec.*`).

## Document layouts

Scaffold a component contract with `claude-code agents brief --shape contract --name <pkg>` (`assets.Shapes` in
`internal/assets/shape.go`; template: [`docs/templates/contract.md`](../../../docs/templates/contract.md)).

| Component section | What the reader needs |
| --- | --- |
| Overview | Responsibility, callers and boundary where work passes to another component or external system. |
| Interface | Public entry points with `[file:symbol]` citations, inputs, outputs and failure behavior. |
| Invariants | Guarantees callers rely on, citing `[file:symbol]` where enforced (or `None`). |
| Side Effects | Observable writes, external calls and state changes, citing `[file:symbol]` (or `None`). |
| Key Files | Primary source files and entry points anchoring the contract. |
| Verification | Applicable manifest-derived build or test command (`//pkg/...` or `//pkg:all` for Bazel, never `:...`). |

Intermediate and root blueprints add `## Child Contracts` linking only verified existing child contracts
(`./child/<target>` or `./child/SKILL.md`), rolling up child responsibilities once at the level that enforces them.

Check external dependency APIs against current docs (`skills/web-explorer/SKILL.md`), not memory, before citing them.

## Typed `subtree_index` and deterministic verification

Every entry in `subtree_index` (`internal/assets/brief/handback.schema.json`, `wire.SubtreeIndexSchema`) must cite
exact `[file:symbol]` (or `["None"]`) on `interface`, `invariants` and `side_effects` — never infer RPCs, routes,
status enums or invariants from filenames alone:

```json
{
  "subtree_index": [
    {
      "path": "internal/cli",
      "summary": "Top-level CLI verb dispatch and flag parsing.",
      "interface": ["[internal/cli/plan.go:cmdPlanPartition] Dispatches plan partition flags and modes."],
      "invariants": ["[internal/cli/plan.go:cmdPlanPartition] Rejects --read-only with --contract (exit 2)."],
      "side_effects": ["[internal/cli/plan.go:cmdPlanPartition] Writes partition JSON or text to stdout."],
      "key_files": ["internal/cli/plan.go", "internal/cli/plan_partition.go"]
    }
  ]
}
```

`waves.VerifyContracts` (`internal/agent/waves/contract_verify.go`) deterministically checks: (1) every non-`None`
`interface`/`invariants`/`side_effects` item carries a `[file:symbol]` citation that exists on disk (Go AST + text
match), (2) every relative Markdown link resolves inside the repo, (3) required headings match the `contract` /
blueprint shape, and (4) Go/Bazel verification targets exist and use valid syntax. On leaf timeout/failure, Go records
`wire.SubtreeFailedSummary` without clobbering existing human docs.
