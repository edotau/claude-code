# Package contract template

The package contract scaffold is built from the `contract` row of `assets.Shapes` (`internal/assets/shape.go`).
Method and partition workflow:
[`skills/subagent-workflows/references/package-contracts.md`](../../skills/subagent-workflows/references/package-contracts.md).

```bash
claude-code agents brief --shape contract --name <repo-relative-pkg> --description "<one-line summary>"
claude-code agents brief --shape contract --name <repo-relative-pkg> --description "<one-line summary>" --write
claude-code plan partition <path>... --contract --run "Document package contracts"
claude-code plan partition <path>... --read-only --run "Extract subtree contracts" --format json
```

`--write` creates `<pkg>/README.md` and refuses to overwrite an existing file.

## Component contract (`<pkg>/README.md`)

```markdown
# `<repo-relative-pkg>`

## Overview

<Responsibility, callers and the boundary where work passes to another component or external system.>

## Interface

- `<Symbol>` — <inputs, outputs and observable failure behavior>.

## Invariants

- <Guarantee callers can rely on, the conditions under which it holds and where it is enforced.>

## Side Effects

- <Observable writes, external calls and state changes, including when they occur.>

## Key Files

- `<file.go>` — <entry points, invariants or tests anchoring this contract>.

## Verification

- `rtk go test ./<repo-relative-pkg>`
```

## Intermediate or root blueprint (`README.md`)

For a grouping directory or repository root, state the subtree's boundary, link each child contract with a one-line
responsibility summary, trace calls or data crossing child boundaries, list shared invariants once at the level that
enforces them, and give the group's verification command.
