# Plan: Platform foundations, storage primitives and slim binaries

Suggested slug: schema-platform-foundations

Date: 2026-12-04. Snapshot: `/Users/edotau/.claude` codegraph audit (140 packages, 323,816 non-test Go LOC).

Status: draft. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is written
from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at `/Users/edotau/.claude` as reference only.

## Context

**Why this plan exists (codegraph findings).** In the old repo, the highest-fan-in packages are all foundation
primitives that had no design catalog yet:

| Old package | Callers (files) | Fan-in (pkgs) | Non-test LOC | Defect today |
| --- | --- | --- | --- | --- |
| `internal/platform/paths` | 419 | 90 | 2,913 | `plans.Home` hardcoded at 22 call sites; no `PLANS_DIR` / `PLAN_DRAFTS_DIR` override |
| `internal/platform/textutil` | 292 | 87 | 2,404 | mixed text helpers, build version, hashing and formatting in one bucket |
| `internal/platform/proc` | 261 | 78 | 2,240 | 29 files; env scrub rules entangled with driver-specific variable lists |
| `internal/cli/ui/helptext` | 116 | 32 | 1,077 | lived inside `cli/ui/`, causing 47 upward imports from lower layers |
| `internal/platform/vault` | 99 | 33 | 2,435 | mixes crypto/storage with provider/agent record structs |
| `internal/platform/schemas` | 55 | 35 | 131 | `Register()` called from `init()` (blank-import reliance) |
| `internal/platform/parallel` | 51 | 29 | 129 | Wave-1 hub, unplaced in early drafts |
| `internal/cli/ui/ansi` | 30 | 13 | 429 | lived inside `cli/ui/`, causing upward imports |
| `internal/platform/httpx` | 14 | 14 | 162 | unplaced in early drafts |
| `internal/platform/redact` | 12 | 12 | 1,411 | mask daemon client mixed with raw string redactors |
| `internal/platform/audit` | 11 | 11 | 274 | unregistered action list |
| `cmd/{claude-code,harness-hook,rtkwrap,goanalyze}` | — | 0 | 69 | 4 binaries exist, only 1 was listed in the early layout |

**Architectural rules.**

- Rank 0 (`internal/platform/**`) uses the Go standard library only and has zero internal imports.
- Rank 1 (`internal/core/**`) holds types and interfaces only; stdlib only; `within = "free"`.
- Rank 2 (`internal/store/**`) holds persistence primitives (`sqlite`, `statefile`, `vault`, `ledger`).
- Rank 3 (`internal/observe/**`) holds read/append telemetry and audit logs (`audit`, `telemetry`, `price`, `budget`,
  `usageimport`).
- **Explicit registration only** (`2026-12-04-survey-go-projects.md`): no blank-import `init()` wiring. Every binary
  constructs and registers its tables in one explicit `wire` function.

## 1. Rank 0 — Standard-library platform packages (`internal/platform/`)

### 1.1 `platform/paths` — Config, state, repo and the single plans resolver

| Responsibility | Contract |
| --- | --- |
| Config & state roots | `ConfigDir()`, `StateDir()`, `CacheDir()`, `RepoRoot(cwd)` via `CLAUDE_CONFIG_DIR` or `~/.claude`; canonicalized with `filepath.EvalSymlinks` |
| **Single plans resolver** (`2026-12-04-rulings.md`) | `ResolvePlans(repoRoot, flagPlans, flagDrafts string) PlansPaths` returning `{Plans, Drafts string; PlansSource, DraftsSource PathSource}` where `PathSource` is `flag \| env \| vault_env \| default`. Precedence: CLI flag → process env (`PLANS_DIR`, `PLAN_DRAFTS_DIR`) → harness stored env → defaults (`<repo>/plans`, `<state>/drafts`). Relative values resolve against `repoRoot`. Fixed at session launch and exported to child sessions |
| Visibility | `claude-code paths plans` (or `doctor paths`) prints both resolved paths and their `PathSource` |
| Vendor homes | `ClaudeDir()`, `CodexHome()`, `CopilotHome()`, `GeminiDir()`, `OpencodeConfigDir()` — read-only path calculators; no file I/O |
| Build stamp | `BuildStamp` set via `-ldflags -X` at compile time |

### 1.2 `platform/fsx` — Atomic I/O and locks

- `WriteAtomic(path, data, perm)` — temp file in same directory + `Sync` + `Rename` so readers never observe half-written JSON.
- `AppendLine(path, line, perm)` — single `O_APPEND` write with optional advisory `flock` (`platform/fsx/flock_{unix,windows}.go`) for logs whose lines may exceed 4 KiB.
- `Canonical(path)` — absolute, symlink-resolved path; safe `Within(root, target)` check preventing `..` escapes.
- `Walk(root, ignore)` — deterministic walk skipping `.git`, `vendor`, `node_modules`.

### 1.3 `platform/proc` — Process groups, liveness and env scrubbing

- `Run(ctx, Spec) (Result, error)` — spawns child in its own process group (`Setpgid: true`), kills the entire group on context cancel (SIGTERM, grace window, SIGKILL) so no orphan vendor CLI survives a timeout.
- `GitNUL(ctx, dir, args...)` — runs git with `-z` and parses NUL-separated output without quoting ambiguity.
- `StartTime(pid int) (string, error)` — OS process start token (guards PID reuse across `ServerRuntime`, `Dispatch`, `Claim`, `Slot`, `Hold`).
- `Alive(pid int, start string) bool` — single liveness test used by reaper, lease pool, slots, claims and run-resume ownership.
- `PeerUID(conn *net.UnixConn) (int, error)` — OS socket credential check for `mask.sock` and `live` sockets.
- `ScrubEnv(env []string, rules EnvRules)` — deterministic name-based env filter (no value-shape heuristics, per R40).

### 1.4 `platform/ansi` and `platform/textx` — Terminal output at rank 0

Moving pure terminal helpers out of `cli/ui/` to rank 0 eliminates the 47 upward imports found in the old tree:

- `platform/ansi`: TTY detection, `NO_COLOR` support, ANSI escape helpers, fixed-width 80-column table renderer, semantic colors (`ok`, `warn`, `err`, `dim`).
- `platform/textx`: frontmatter splitter (`---`), deterministic wrapping, short-home formatting (`~`), slug validation, SHA-256 short hashes, **secret-safe printing** (`PrintSecrets` — prints sensitive tokens only to an interactive terminal, never logs or pipes, honoring R14).

### 1.5 `platform/parallel`, `platform/httpx`, `platform/redact`, `platform/shell`, `platform/os`

- `platform/parallel`: bounded worker pool `Map[In, Out](ctx, workers, items, fn)` preserving input declaration order (crewai-go pattern from `survey-go-projects.md`).
- `platform/httpx`: shared `http.Client` constructors (connect/TLS/header timeouts, loopback-only transport, no silent infinite waits).
- `platform/redact`: secret-pattern redactor (`cct_`, `cck_`, `ccp_`, `ccd_`, PEM blocks, registered vault values), `MaskingWriter` wrapping `io.Writer`, and client for `mask.sock` (`POST /mask`).
- `platform/shell`: shell command lexer, wrapper unwrapper (`env`/`sudo`/`time`), git subcommand/flag classifier, and `WordFile` loader (detailed in [2026-12-04-schema-rtk-skills-index.md](2026-12-04-schema-rtk-skills-index.md)).
- `platform/os`: OS-specific stdlib wrappers (`clipboard` macOS bridge / pbcopy / wl-copy; `launchd` plist generation and `launchctl` helpers).

## 2. Rank 2 — Persistence primitives (`internal/store/`)

### 2.1 `store/sqlite`

- One wrapper over `modernc.org/sqlite` (pure Go, no cgo).
- Standard pragmas applied on every open: `journal_mode=WAL`, `synchronous=NORMAL`, `foreign_keys=ON`, `busy_timeout=5000`.
- `OpenReadOnly(path)` (`?mode=ro&_query_only=1`) for fast hooks, MCP read tools and `statusline`.
- `Migrate(db, steps []Step)` keyed on `PRAGMA user_version` with pre-migration file backup before schema bumps.

### 2.2 `store/statefile` — Versioned files, schema registry and writer registry (R42)

Replaces `internal/platform/schemas` with explicit registration (no `init()` panics):

| Type | Fields | Purpose |
| --- | --- | --- |
| `Format` | `Name`, `Owner`, `Kind` (`record \| log \| cache \| store \| wire \| derived`), `Glob`, `Version`, `Clean`, `Keep`, `Migrate` | Every persisted file format declared in one table |
| `Registry` | `Register(Format)`, `Decode(name, raw, dst)`, `All()` | Step-by-step migration from older `schema` versions; rejects `schema > Version` with `ErrNewer` |
| `WriterManifest` | `pkg -> []path_pattern` | Machine-checkable list of which packages write which state paths (replaces `testdata/writers/<pkg>.txt`, R42) |

### 2.3 `store/vault` — Greenfield sealed store

Keeps bbolt (`go.etcd.io/bbolt`, per access catalog D12) with clean separation from provider/agent structs:

- **Buckets:** `meta` (`schema=1`, `vault_id`, `kid`), `secrets` (AES-256-GCM sealed values using HKDF-SHA256 subkey derived from root key + `vault_id` + secret name), `env` (non-secret harness env including `PLANS_DIR` / `PLAN_DRAFTS_DIR`), `overlay` (JSON documents: `providers`, `capabilities`, `routing`, `models`, `proxy-teams`, `agent-records`), `cache`, `settings_backups` (ring-capped at 20 snapshots).
- **Greenfield root-key bootstrap (empty directory):**
  1. Check `HARNESS_VAULT_KEY` env → OS keyring (macOS Keychain / Linux secret-service) → configured key command.
  2. On first run (`vault init` or first `vault set`), mint 32 random bytes, store in OS keyring (or print once to TTY if headless), write `vault_id` and `kid: k1`.
  3. Key rotation (`vault rotate-key`): mints `kid: k(n+1)`, re-seals every row in `secrets` inside one bbolt write transaction, updates `meta.kid`.
- **Optional one-shot import:** `claude-code vault import --from /Users/edotau/.claude/state/vault.db` copies selected secrets/overlays by name on explicit request (never automatic).

## 3. Rank 3 — `observe/audit`

Append-only `state/audit.jsonl` (`schema: 1`, RFC3339 UTC, `action`, `actor`, `subject`, `detail`, `trace`, never secret values) with typed `Action` enum covering: `vault_set`, `vault_rm`, `vault_rotate`, `provider_switch`, `model_pin`, `router_fallback`, `spend_cap_hit`, `resolve_out_of_scope` (access D2), `lane_land`, `lane_eject`, `config_write`.

## 4. Rank 13 — Multi-binary `cmd/` architecture (3 binaries approved, owner 2026-12-04)

Compiles three binaries concurrently with content-stable build stamps and macOS codesigning (`cmd/goanalyze` is
dropped; Go complexity/comment checks fold into `claude-code graph check`):

| Binary | Entrypoint | Output | Imports (max layer) | Why separate |
| --- | --- | --- | --- | --- |
| Main CLI | `cmd/claude-code` | `bin/claude-code` | `internal/cli` (`reach: next-lower`) | Full CLI, proxy daemon, drivers, workflows, TUI |
| Hook dispatcher | `cmd/harness-hook` | `bin/.hookd` | `internal/hooks` (`main-slim`) | Runs on every tool call/prompt; stays under 27 MiB and avoids linking TUI/SDKs |
| Shell PATH shim | `cmd/rtkwrap` | `bin/.rtkwrap` | `internal/tool/shellwrap/shim` (`main-slim`) | Runs on every shell command in Pi/external CLIs; < 5 ms startup, precompiled rules, no YAML/SQLite |

## 5. Open decisions

- [x] **D1 — Binary count (approved, owner 2026-12-04):** 3 binaries (`claude-code`, `.hookd`, `.rtkwrap`), folding
  Go complexity/comment checks into `claude-code graph check` and dropping `cmd/goanalyze`.
- [ ] **D2 — `PLANS_DIR` and `PLAN_DRAFTS_DIR` env variable names.**
  Confirmed in [2026-12-04-rulings.md](2026-12-04-rulings.md); defaults `<repo>/plans` and `<state>/drafts`. Answer: —
- [ ] **D3 — `mask.sock` hosting.**
  (a) Hosted by the proxy daemon (as today), client in `platform/redact`. (b) Standalone on-demand daemon.
  Recommended: (a) — one standing daemon process. Answer: —
