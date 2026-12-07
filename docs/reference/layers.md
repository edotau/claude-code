# Layer Architecture (`internal/assets/layers.toml` and `claude-code graph check`)

The repository enforces a strict 14-rank downward dependency graph declared in
[internal/assets/layers.toml](../../internal/assets/layers.toml) (with optional working-tree override `layers.toml` at
the repo root) and audited by `claude-code graph check` (`internal/tools/codegraph/layers`).

## 1. The 14 Layers (Lowest to Highest)

Imports may only point from a **higher rank** to a **lower rank** (`from.rank > to.rank`). A layer at rank $R$ never
imports a package at rank $> R$.

| Rank | Layer name | Directories (`dirs`) | `within` | `reach` | `external` | Role |
| --- | --- | --- | --- | --- | --- | --- |
| `0` | `platform` | `internal/platform/**`, `internal/assets/**` | `isolated` | `any-lower` | `std` | OS/fs/proc/text/redact/shell helpers and embedded data; stdlib only |
| `1` | `core` | `internal/core/**` | `free` | `any-lower` | `std` | Pure types and interfaces (`type`, `interface`, `const`, `method` only) |
| `2` | `store` | `internal/store/**` | `isolated` | `any-lower` | `any` | Persistence primitives: `sqlite`, `statefile`, `vault`, `ledger` |
| `3` | `observe` | `internal/observe/**` | `isolated` | `any-lower` | `any` | Measuring, never deciding: `telemetry`, `price`, `budget`, `usageimport`, `audit` |
| `4` | `provider` | `internal/provider/**` | `isolated` | `any-lower` | `any` | Provider `registry`, `auth`, `inventory`, and `routing` (`models`, `table`, `quota`, `slots`, `pick`) |
| `5` | `proxy` | `internal/proxy/**` | `isolated` | `any-lower` | `any` | Loopback model router: `msg`, `dialect`, `upstream`, `ladder`, `builtin`, `team`, `session`, `daemon` |
| `6` | `tools` | `internal/tools/*/**`, `internal/bank/**`, `internal/dbsqlx/**` | `isolated` | `any-lower` | `any` | Agent and harness tools (`codegraph`, `toolset`, `vendorcfg`, `shellwrap`, `skilldoc`, `instruction`, `mcp`, `web`, `browser`, `pki`, `analyze`), `bank` (`memory/`), and `dbsqlx` memory backends |
| `7` | `driver` | `internal/driver/*/**` | `isolated` | `any-lower` | `any` | Unified `Driver` interface and one directory per vendor CLI or server |
| `8` | `dispatch` | `internal/dispatch/**` | `isolated` | `any-lower` | `any` | Child launch environment, live socket, takeover, envelope, contract, tree |
| `9` | `flow` | `internal/flow/**` | `isolated` | `any-lower` | `any` | Orders, stages, gates, plans, `lane` (`gitx`, `refs`, `seed`, `pool`, `gate`, `train`, `sweep`), `coord`, `review`, `workflow` |
| `10` | `hooks` | `internal/hooks/**` | `isolated` | `any-lower` | `any` | Hook dispatcher and modules (`rewrite`, `guide`, `remember`, `spawn`, `filing`, `claims`, `mask`) |
| `11` | `ops` | `internal/ops/**` | `isolated` | `any-lower` | `any` | `doctor`, `setup`, `configure`, `install`, usage reports, statusline, editor sync, remote devices |
| `12` | `cli` | `internal/cli/**` | `isolated` | `any-lower` | `any` | Top-level verb dispatch, flag parsing, and text/JSON formatting |
| `13` | `main` | `cmd/claude-code/**` | `isolated` | `next-lower` | `any` | Full CLI `func main` only; imports `internal/cli` (`rank 12`) and nothing below |
| `13` | `main-slim` | `cmd/harness-hook/**`, `cmd/rtkwrap/**` | `isolated` | `any-lower` | `any` | Slim standalone binaries (`.hookd <= 27 MiB`, `.rtkwrap < 5 ms`) that never link `cli` or vendor SDKs |

## 2. Rule Semantics (`layers.toml`)

- **`within = "isolated"` (default):** distinct peer units inside the same layer cannot import each other. A glob with
  `*` such as `internal/tools/*/**` makes each tool directory (`tools/codegraph`, `tools/skilldoc`, `tools/instruction`,
  `bank`) its own unit: `tools/codegraph` may import `tools/codegraph/extract`, but importing `tools/skilldoc` or
  `internal/bank` is reported as `sideways`. Sibling units communicate through `internal/core/*` interfaces (`rank 1`,
  where `within = "free"`) and are wired at `hooks` (`rank 10`), `ops` (`rank 11`), or `cli` (`rank 12`).
- **`reach`:** `any-lower` (default) allows importing any lower rank; `next-lower` (`cmd/claude-code`) allows importing
  only `rank - 1` (`internal/cli`).
- **`external`:** `std` (`platform` and `core`) forbids third-party module imports; `any` allows vetted third-party
  packages.
- **`declares`:** restricts top-level symbol kinds in `core` to `["type", "interface", "const", "method"]` so package
  functions and mutable globals cannot accumulate in `internal/core/**`.
- **`[[allow]]` waivers:** every waiver row (`from`, `to`, `reason`, optional `until`) requires a non-empty `reason`.
  Waivers that match no actual import edge are reported as `stale_waiver`.

## 3. Violation Kinds (`claude-code graph check`)

`claude-code graph check` is report-only by default (exits 0 per R40; pass `--exit-code` to exit 1 on findings):

| Kind | Meaning |
| --- | --- |
| `upward` | Package at rank $R$ imports a package at rank $> R$. |
| `sideways` | Package imports a peer unit in the same `within = "isolated"` layer. |
| `skip` | Package with `reach = "next-lower"` imports below `rank - 1`. |
| `external` | Package with `external = "std"` imports a third-party dependency. |
| `shape` | Package declares a symbol kind excluded by its layer's `declares` list. |
| `unassigned` | Go package directory is not claimed by any `[[layer]]` or `ignore` glob. |
| `cycle` | Import cycle among packages or layer directories. |
| `blank_import` | Local package imported via `_ "..."` blank import instead of explicit constructor wiring. |
| `stale_waiver` | `[[allow]]` entry matches no import edge. |
| `func_lines`, `file_lines`, `max_imports`, `max_nesting`, `comment_len` | Go code quality cap breaches (`<= 50` line funcs, `<= 1200` line files, `<= 25` imports, `<= 4` nesting, `<= 120` char comments). |

## 4. Commands

```bash
claude-code graph check [--rules <file|->] [--waived] [--exit-code] [--format text|json]
claude-code graph view --level layer [--format text|json|mermaid|dot]
claude-code graph readme --check
claude-code graph readme --write
```
