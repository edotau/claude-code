# Package contract documentation

How to document package contracts and subtree blueprints, in what order to scout, and how to check the citations.
Start at the requested root. Write only the requested contract, blueprint and index Markdown files within scope; a
source defect found on the way goes in the hand-back. Keep existing human `Overview` and custom sections outside
the generated contract sections.

## Partition, discovery and scouting

Partition the scope with the code graph, then scout each part:

```bash
claude-code graph split <path>... --by dir --format json   # disjoint parts, waves, owns, callers
claude-code graph chunks <path>... --target-lines 1500       # declaration-aligned reading chunks for scouts
claude-code graph symbol <name>                               # resolve a symbol before citing it
claude-code graph dependents <path>                           # who imports the package (the contract's callers)
```

- **One leaf per part, bottom-up:** document leaves first, then their parents, passing each child's summary into its
  parent's brief, so a blueprint rolls up child responsibilities once, at the level that enforces them.
- **Ownership:** each leaf owns exactly one `<dir>/README.md` (or the requested file name); a combined remainder part
  is split by directory so it never collides with the root blueprint.
- **Read-only mapping:** a scout that only returns index entries owns no files and writes nothing.
- **Scouting tools:** `rtk tree`, `rtk ls`, `rtk read`, `rtk rg -n`, `claude-code graph callers|callees|symbol`.
- **Read order and chunking:** list top-level symbols first, then read non-test files over 1,500 lines in the chunks
  `graph chunks` prints. Order: (1) contracts, schemas and manifests (`.proto`, `.graphql`, SQL DDL, headers,
  `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`, `BUILD`), (2) entry points, then source files
  alphabetically, (3) configs up to 200 lines. Skip test files and generated files.

## Document layouts

Template: [`docs/templates/plan.md`](../../../docs/templates/plan.md) is the only template in the tree today, so a
contract follows this section table:

| Component section | What the reader needs |
| --- | --- |
| Overview | Responsibility, callers, and the boundary where work passes to another component or system. |
| Interface | Public entry points with `[file:symbol]` citations, inputs, outputs and failure behaviour. |
| Invariants | Guarantees callers rely on, citing `[file:symbol]` where enforced (or `None`). |
| Side Effects | Observable writes, external calls and state changes, citing `[file:symbol]` (or `None`). |
| Key Files | Primary source files and entry points anchoring the contract. |
| Verification | The build or vet command for the package (`go build ./<pkg> && go vet ./<pkg>`). |

Intermediate and root blueprints add `## Child Contracts`, linking only child contracts that exist.

Check external dependency APIs against current docs (`skills/web-explorer/SKILL.md`), not memory, before citing them.

## Index entries and verification

Each scout and leaf returns one index entry per directory it read, in its hand-back `summary` or as a JSON block in
its report. Every non-`None` item on `interface`, `invariants` and `side_effects` cites an exact `[file:symbol]`;
never infer routes, status enums or invariants from file names:

```json
{
  "path": "internal/dispatch/exec",
  "summary": "Supervises one dispatch: walks route hops, runs the watchdogs and writes the record.",
  "interface": ["[internal/dispatch/exec/supervisor.go:Supervisor.Run] Runs a launch over hops in order."],
  "invariants": ["[internal/dispatch/exec/record.go:dispatchRun.save] The record is written atomically."],
  "side_effects": ["[internal/dispatch/exec/record.go:dispatchRun.appendEvent] Appends <id>.events.jsonl."],
  "key_files": ["internal/dispatch/exec/supervisor.go", "internal/dispatch/exec/record.go"]
}
```

The main session checks every return before accepting it (`../SKILL.md` → Core directives 4):

1. Each `[file:symbol]` exists: `claude-code graph symbol <symbol>` resolves it in that file.
2. Each relative Markdown link resolves inside the repository.
3. The required headings above are present.
4. The verification command runs and exits 0 in the lane.

A leaf that times out or fails is recorded with its reason, and the existing human docs stay as they were.
