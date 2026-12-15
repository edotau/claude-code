---
scope: global
---

# Testing Reference

How tests are named, scoped, written and triaged. The two rules that hold while writing code are in
[rules/testing-guidelines.md](../../rules/testing-guidelines.md); scan entries drawn from this file are indexed in
[scan.md](scan.md).

Order, always: **run it live -> pin what you observed** (`rules/quality.md` -> Verification Order). Fewer tests that
guard real breakage beat many that need repair: judge every test by three questions in order — does it show **how the
function is used** (reads as documentation), does it **run fast**, and can its **package be tested by itself**?

## Test file names

A test file is named after the one source file it tests, and a source file has at most three test files:

| File | Holds |
| --- | --- |
| `<source>_test.go` | tests of `<source>.go` |
| `<source>_benchmark_test.go` | its `Benchmark*` functions |
| `<source>_regression_test.go` | manual-only tests pinning a fixed bug (`//go:build regression`, `Test*Regression*`; run via `make test-regression`) |

No `integrity_test.go`, no file named after the package, no other suffix. A test goes with the source file whose
symbols it calls most; a helper sits in the test file that uses it most. A new source file's tests start a new file.

## Live first, then tests

**Run the change on its real surface (verb, hook, endpoint, make target) with real input before adding or repairing any
test.** A test written first pins a guess, not behavior.

- **A bug fix's live run is the RED:** reproduce it, state the root cause ("X because Y"), fix, re-run the same command.
- **Repairing existing tests** broken by an intentional change is not new testing; update expectations against behavior,
  never deleting or skipping assertions.
- **No real input:** say so, ask for what is needed, and mark anything written as unverified.

## Smoke test on real models

`make smoke` (`claude-code doctor smoke`, `internal/cli/doctor_smoke.go`) proves the dispatch paths end to end in about a
minute. Run it after a change to dispatch, workflow, a driver, the proxy or the model catalog. It is never part of bare
`doctor` or of `make test`, because it calls paid models. Each step is judged by what happened, not by a status:

| Step | Proof |
| --- | --- |
| Every agent on its runners, one model per wire | Each fixes a planted one-line bug in its own worktree; every program prints the right output on the folded commit |
| `review run` | The reviewer's own edit makes the program right |
| Context window | A model reads a chain of files larger than its window; the record names the catalog's window and the log shows a compaction |
| OpenCode middle | A Pi worker on the chosen model did the work |
| Background | Wait, the end notice for the starting session, cancel, takeover |
| Live session | Steer answers from the held context, then close |
| Home configs, main checkout | Unchanged |

A planted program that is already right fails the run, so a step cannot pass without doing its work. A new bug class gets
a program in `internal/ops/doctor/smoke/` (line one is the right output). Failed runs keep their temp folder and name it.

## Several worktrees: test once, at head

Subagents and worktree leaves validate their owned work with static checks only: `go build <pkgs>`, `go vet <pkgs>`,
`gofmt -l`, and `claude-code graph check --exit-code`. By default leaves run no `go test` of any shape; the
coordinating session runs `go test` once at the working-branch head after landing (and reports any package over 5 s as
slow). A task whose done check names `go test`, a benchmark or a timing gate overrides that default: the leaf runs
those commands as written, scoped to its owned packages, and does not hand back `BLOCKED` to leave them to the
coordinator.

Heavy runs (capacity benchmarks, long soaks, timing gates) belong on another host over Tailscale (`claude-code remote`)
or in a container, never where active sessions work.

A plan task that benchmarks or runs regression suites is sized for the time it takes (owner, 2026-12-14):

- `go test` stops at 10 minutes by default; a done check that runs a slow suite or benchmark passes an explicit
  `-timeout` (for example `-timeout 30m`) sized to a measured run.
- Regression test files (`*_regression_test.go`) carry `//go:build regression` so default `go test`, `make test`,
  `go vet`, and `workflow eval` skip them completely (zero compile or run overhead); run them manually via
  `make test-regression`. Keep every regression suite fast (`<= 2s`, hermetic) — long-running regression suites do not
  belong on the local working tree.
- Orders whose `verify`, `owns`, or `brief` includes explicit regression or race suites (`-tags=regression`,
  `*_regression_test.go`, or `-race`) automatically extend the default `plan run` order deadline from `30m` to `45m`
  (`orderDeadline`) and the merge-train wait from `10m` to `20m` (`orderLandWait`), and background session watchers
  extend wait timers accordingly (`>= 1800s–2700s`).
- A package whose own tests or benchmarks run for minutes gets its own task, or the task is split so each one owns one
  package with a gate that finishes in a few minutes (the `internal/platform/parallel` brownout test takes 1.16 s under
  `-race -short` since `864d1e7fc`).
- Timing gates run one at a time with no other lane active; a gate measured beside running lanes is a retry, not a
  verdict. The `benchmark` workflow marks such a run `contended` and its gate reports `CONTENDED`; every `go test`
  and test-binary call it makes carries its own timeout under the stage cap.

## What gets a test, and what never does

Write new tests only when the owner approves testing for a finished feature, and write only tests that guard real
behavioral defects (a parse, a lossy merge, a security boundary, a routing or concurrency invariant).

- **Never gets a test** — check it live instead:
  - **Configuration and preference:** where a setting lives, a value the owner picked, a layout.
  - **Copies of an asset:** golden files, hash pins, copied templates, help or notice text. Editing a config, template,
    or text file must never force a test edit.
  - **Plumbing:** trivial getters/setters, settings merges, config fills, notice formatting, code with no caller.
  - **Renames, moves, and deletions:** refactors rewrite assertions against behavior, never value pins.

## What every test must satisfy

- **Earns its place:** extend an existing test that already builds the fixture when adding a case; build read-only setup
  once per test parent rather than inside loops; drop any launch, vault, or record the assertion does not need.
- **Usage-as-documentation:** each test shows a real caller using the public package API cleanly.
- **Shapes and edges, not values:** exercise worst cases — empty, single element, boundary, malformed input, concurrent
  access, present-but-empty. Feed parsers real bytes.
- **Equivalence:** assert the fast path actually ran (call count or cache key) against a deterministic oracle.
- **Hermetic boundaries:** never reach the internet or machine services (live proxy, Magnitude, Jev, Tailscale, `ssh`)
  or spawn a real agent CLI. Mock only real boundaries (network, model calls, clock, external CLIs, process scans) using
  in-process `httptest.NewServer` or test-owned stub transports, dialers, or Unix sockets in `t.TempDir()`.
- **Owned data only:** read and write only test-created data (`testdata/`, `t.TempDir()`, structs in the test). Never
  touch `~/.claude`, the live vault, macOS Keychain (`t.Setenv("CLAUDE_CODE_VAULT_KEY", ...)`), live `memory/`, `state/`,
  `settings.json`, or `plans/`, even read-only.
- **Minimal seams:** run nonmocked code against a hermetic `CLAUDE_CONFIG_DIR` (`t.TempDir()`). Treat more than two
  mocks as a missing seam; restore swapped package vars with `t.Cleanup`.
- **Fast:** keep each test to milliseconds and package runtime to at most 0.5 s (hard slow threshold: 5 s). Never
  `time.Sleep` (wait on events, channels, or tiny contexts), never run a background daemon, never spawn external
  binaries; shrink timeouts via options or package vars.
- **Every system:** one versatile test body for every OS — no single-OS test files or platform-specific seams.
- **No credential shapes:** use plain gibberish (`"opaque-fixture-alpha-12345"`); never put vendor credential prefixes
  (`dapi`, `dose`, `ghp_`, `github_pat_`, `sk-`, `tskey-`, `AKIA`, `xox`, `eyJ`, …) or strings matching a vendor token's
  length and alphabet anywhere in test files, even assembled at runtime. Check token-shape regexes live.
- **Documentation hosts only:** use made-up hostnames (`devhost`) and RFC 5737 / RFC 3849 addresses (`192.0.2.0/24`,
  `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`).
- **Boundary errors first:** test error paths first at boundaries; assert required fields are present and sensitive
  fields are absent.
- **File caps:** test files stay `<= 1500` lines, functions `<= 50` lines where practical, comments one line `<= 120`
  chars explaining why/invariants only.

## Triaging a failing test

When a test fails at head, classify it with evidence before touching code:

1. **Test wrong:** the contract changed intentionally — update the expectation while keeping the behavioral intent.
2. **Code wrong:** genuine regression — fix the production defect and re-run the failing test by name.
3. **Vacuous:** the test no longer exercises its subject — rewrite against real behavior or delete with owner approval.

Never weaken an assertion to go green, edit a migration to satisfy a stale fixture, or invent a custom test framework.
