---
when: writing, repairing, or scoping tests across any language
paths:
  - "**/*_test.go"
  - "**/test_*.py"
  - "**/*_test.py"
  - "**/*.test.ts"
  - "**/*.spec.ts"
  - "**/tests/**"
  - "**/testdata/**"
---

# Testing Guidelines

Order, always: **run it live → pin what you observed** (gate order: `quality.md` → Verification Order). Fewer tests
that guard real breakage beat many that need repair: "we fall into the trap of always spending more time on test
repairs for tests that we didnt need in the first place" (owner).

## Live first, then tests

**Run the change on its real surface (verb, hook, endpoint, make target) with real input and show the output before
writing any NEW test.** A test written first pins your guess, not the behavior.

- **A bug fix's live run is the RED:** reproduce it, state the root cause ("X because Y"), fix, re-run the same
  command; the before/after output is the evidence.
- **Repairing existing tests** the change breaks is not new testing; the implementer or a repair leaf does it.
- **No real input:** say so, ask for exactly what is needed, and mark anything written as unverified.

## Several worktrees: test once, at land

Tree selection, commits, the lane gate, landing and cleanup: `rules/workflow-tree.md` → Worktrees. A
subagent, test-repair leaves included, validates its owned work with static checks only: `rtk go build <pkgs>`, `go vet
<pkgs>`, `claude-code agents lint <files>` (compile, type-check, lint, caps, `vet (tree)` rows one hop out). It runs no
test and writes none (`quality.md` → Verification Order step 3), never repo-wide `./...` or `agents diff --check`
without `--gates` (that runs `go build ./...` and package tests); `safety-scan` rewrites or denies leaf test runs and
denies whole-suite runs to agents and in linked worktrees.

Heavy runs (capacity benchmark, long soak, timing gate) run on their own machine: a podman pod, Databricks cluster or
another host over ssh, never where sessions work.

### Lane gate

Static checks, then the review loop (`quality.md` → Completion). Lane-land readiness is build + vet only; tests run
once, at land (Land test). Review fixes never re-trigger a test run.
In a collector about to land, the main session may run narrowed tests (named targets or files): `worktree gate --scope
<list> --run` runs the scoped gate once and prints its result as JSON.

### Land test

The home for land, test and push (R23). `claude-code worktree land <lane>` lands a lane's commits on the working-branch
head; `--drain` lands every ready or staged lane as one reviewed batch; lanes created from a
collector are collapsed into it first.

- **One run, before the fast-forward:** after the rebase and any conflict fixes, one uncached `go test` runs over the
  changed and directly importing packages on the rebased tree, never per review round. A drain batch gets one such
  run over its combined tree. A lane that changes non-test Go also runs `./internal/platform/schemas` (TestWriters,
  the writer registry; owner, 2026-12-03).
- **Early run:** `review loop` starts the same scoped test on the lane's HEAD commit, in its own worktree, beside
  round 1. Each passing package leaves a stamp keyed by its own and its dependencies' trees; the land test skips a
  package whose stamp still matches the rebased tree and runs the rest. A failure there is printed and stops nothing.
- **Red run:** a failure holds the lane and nothing lands red; the output names the failing package and the lane's
  session fixes it (TEST below triages).
- **New tests (R41):** a lane that adds a test function is refused until the owner approves it
  (`worktree land --allow-new-tests <lane>`); a moved or rewritten test keeps its name and passes,
  unless its whole package then runs over a quarter and over a second longer than at the lane's base.
- **Slow packages (R21):** a changed package whose tests take over 5 s lands and is reported as a `slow:` line;
  only a package holding a changed file in its own directory counts, importers run without tripping it.
- **Push:** the landed head passed its land test. `claude-code worktree checks --passed` prints it with its push
  command and the commits still waiting. The full build and `make audit` run before a push.

## What gets a test, and what never does

- **Gets one:** behaviour whose break would do damage: a parser, a merge that could lose data, a security boundary,
  a routing decision. One basic test per feature is optional, under 5 s (R21; a longer one needs the owner's yes),
  calling the real code (never a copy of its logic) and failing when that behaviour is removed; a test that still
  passes then is deleted. Corner cases and per-bug regressions are proposed in the hand-back (the case, what it
  guards, its runtime), not written.
- **Never gets one** (owner, 2026-11-26); check it live instead:
  - **Configuration and preference:** where a setting lives, a value the owner picked, a layout.
  - **Copies of an asset:** golden files, hash pins, copied template, help or notice text. Editing a config, template
    or text file never forces a test edit.
  - **Plumbing:** settings merges, config fills, notices.
  - **Renames, moves and deletions.** A refactor that breaks only tests rewrites them against behaviour.
- **The main session or a workflow test stage** writes only repairs of tests its edits broke, plus the feature's basic
  test.

## A test must guard

- **Earns its place** (owner, 2026-12-03; also the first step when a gate blocks a test) — Extend a test that already
  runs this fixture and call with a row, step or assertion; name what only it covers (per-test `-coverprofile`) or
  asserts; build read-only setup once per binary or parent, above any loop; drop a vendor launch, vault or record
  the assertion does not need, and a "healthy" first run the real assertion already proves.
- **Shapes and edges, not values** — Build the defect's worst case: empty, one element, boundary, malformed,
  concurrent, present-but-empty. Derive expected values from fixtures; feed parsers real bytes.
- **Equivalence** — Assert the fast path actually ran (call count or cache key) against a deterministic oracle.
- **Hermetic boundaries** — Never reach the internet or machine services (proxy, Magnitude's local model, Jev,
  Tailscale, `ssh`), or spawn a real agent CLI. Mock only real boundaries (network, model calls, clock, external
  CLIs, process scans) at the consumer. Use an in-process `httptest` server or test-owned stub transport, dialer or
  binary, with replies defined in the test. If the code has no seam and the test is not worth one, delete the test.
- **Network enforcement** — Keep `internal/platform/nonet` refusing DNS in every Go test binary; audit loopback by
  running the suite once under a sandbox (macOS `sandbox-exec` blocking remote network and those service ports).
- **Owned data only** — Read and write only test-created data: `testdata/` fixtures, files in `t.TempDir()` or
  structs in the test. Never access the live memory store, vault, `state/`, settings, plans or a user cache, even
  read-only. Put real-data checks in a verb's preflight or a `doctor` row.
- **Minimal seams** — Run nonmocked code against a hermetic config dir (`t.TempDir()`, `CLAUDE_CONFIG_DIR`).
  Treat more than two mocks as a missing seam; in Go, use a package var swapped and restored with `t.Cleanup`.
- **Fast** — Keep each test to milliseconds and added package time to at most 0.5 s. Never sleep (wait on the
  event or `synctest`), run a daemon or spawn a binary, the test binary included; shrink timeouts via package vars.
- **Every system** — Use no single-OS test or seam; state each system's expectation in one body. Keep runtime skips
  per `go.md` → Tests.
- **No credential shapes** — Use plain gibberish; never use values starting with vendor prefixes (`dapi`, `dose`,
  `ghp_`, `github_pat_`, `sk-`, `tskey-`, `AKIA`, `xox`, `eyJ`, …) or matching a vendor credential's length and
  alphabet, even assembled at runtime. Check token-shape code live.
- **Documentation hosts** — Use made-up hostnames (`devhost`) on documentation addresses (`192.0.2.0/24`,
  `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`).
- **Boundary errors first** — Test error paths first at boundaries; assert required fields are present and sensitive
  fields absent.
- **Stop and ask** — Ask rather than guess when behaviour is indeterminable or changes touch API or DB contracts,
  auth, permissions or PII.

## TEST

When a test fails, it is guilty until its expectation traces to the spec, the request or observed behaviour; say
which. A repair leaf owns only the named test files; the brief gives the failures and the intended behaviour.

1. Use the captured failures (repair-leaf contract: `quality.md` → Completion → Broken tests; main runs by exact
   name). Main re-runs a red seen under parallel load alone before calling it a regression. Scope: Several worktrees.
2. Classify each failure with evidence: **test wrong** (the contract changed on purpose: update the expectation, keep
   the intent), **code wrong** (report the regression, leave the test) or **vacuous** (it no longer exercises its
   subject: report the lost guard).
3. Repair only test-wrong failures; validate with static checks (`claude-code agents lint <test-files>`) and return the
   patch and captured before-counts. Main reruns the named tests and records the after-counts; a test whose main-session
   rerun still fails after 3 repair patches is reported with its unresolved cause instead.

Never change product code to green a repair, weaken an assertion, edit a
migration to go green, or invent a framework.
