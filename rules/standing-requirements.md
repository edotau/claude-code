---
scope: global
---

# Standing Requirements

The owner's standing rulings for the rebuild, one line each. The cited section holds the full wording; a change is
made there first. Sources: `plans/claude-code/archive/2026-12-04-rulings.md` (R),
`plans/claude-code/2026-12-04-decisions.md` (D) and `CLAUDE.md` (C).

Entries the scan gate enforces or proposes from this file are indexed by id in
[docs/reference/scan.md](../docs/reference/scan.md).

1. **Greenfield:** write every file from an empty directory; old Go code is reference only (R §Scope and method; C 1).
2. **Edit pass:** every prompt or file brought over is rewritten against the new design first (R §Scope and method).
3. **No tests until a feature is finished:** verify with build, vet and live checks; ask to add a new test only
   after the code is complete; repairing an existing test is not a new test (R §Scope and method; D M10).
4. **Build verification:** `go build ./...`, `go vet ./...`, `claude-code graph check`, live checks (C 7; D §3).
5. **No new restriction hooks:** the `scan` gate is the one hook that denies or asks; no other hook module, rule or
   skill restricts (owner, 2026-12-09; R §Scope and method; C 3).
6. **No new restrictions (R40):** every other check reports and never blocks, denies, asks or waits; an entry joins
   the gate only when the owner asks (R §Design rulings; D M3, M4). The one exception is the Stop hold (31).
7. **Strict downward layers:** imports follow `internal/assets/layers.toml`, ranks `0 platform`..`13 cmd` (C 2; D M1).
8. **Three binaries:** `claude-code`, `.hookd`, `.rtkwrap`; quality checks fold into `graph check` (D M2).
9. **Explicit constructors:** no blank-import registration of drivers, codecs, hooks or checks (D C15; C 2).
10. **One-word file names:** no redundant package prefixes, no duplicate or stdlib-colliding names (C 2).
11. **Stdlib first for low-level code only:** API clients and vendor SDKs are judged on fit (R §Design rulings).
12. **Vocabulary:** agent, runner, provider, profile, plain model id; `pi` is a runner (R §Design rulings).
13. **Owner's names stand:** an agent never brings back a name the owner replaced or retired; when the owner
    suggests a retired word, use it without pushback (`coworker` now names a pooled worker process, owner 2026-12-14);
    `opencode serve` is first-class (R §Design rulings).
14. **One name, `vault`:** secrets live only in `state/vault-v1.db` or `auth.command` (R §Scope and method; C 4).
15. **No AI attribution** in commits, pull requests, code comments or generated files, for every provider and agent,
    external ones included (owner, 2026-12-14; C 5; scan `ai-attribution`, `ai-attribution-comment`).
16. **Plans by repository:** one resolver, `PLANS_DIR` / `PLAN_DRAFTS_DIR` (R §Where plans live; D C16).
17. **Plan names:** `YYYY-MM-DD-<slug>.md`; drafts never in the plans directory (R §Plans in this folder).
18. **Availability is a closed list** from valid credentials and served models (R §Design rulings).
19. **Tailscale is the remote engine:** remote runs and Databricks reach ride ssh over the tailnet (R §Design rulings).
20. **Pairing, devices and network are nice to have,** outside the core (R §Design rulings; D F11).
21. **Abilities default to the harness's own** (`plans/claude-code/archive/2026-12-04-schema-drivers-runtime.md` §6).
22. **Memory upkeep is automated by hooks;** notes are never split by length (R §Scope and method).
23. **Old state is not migrated by default;** decided per feature (R §Scope and method).
24. **When unclear and the owner is idle:** keep the old behaviour in the new types (R §Default when unclear).
25. **Typed schemas first; feedback becomes a hook:** agentic inputs and outputs get Go types (R §Design rulings).
26. **Extend before adding:** check the existing modules, mods, verbs and types before a new one (R §Design rulings).
27. **Comments are one-line declaration docs:** <= 120 chars above a declaration or the package doc, every language;
    other context goes to `memory/` or `docs/` (owner, 2026-12-14; `rules/quality.md` → Comments; scan `stray-comment`).
28. **A real branch per worktree:** new work gets a branch in the project's repository, started where the user says
    (fresh from main, or the head of the current branch), and its worktree works on `worktree/<name>`; finished work is
    put in the main folder to review (owner, 2026-12-15; `skills/subagent-workflows/references/worktrees.md`; scan
    `git-branch`).
29. **Reviewers edit; read-only is a choice per task:** the `reviewer` role has tools and write access on any agent,
    runner and route, fixes what it confirms in the reviewed checkout, and lists each fix. `--read-only` is for a
    caller who wants a quick look; no role, code path, brief or skill turns it on by itself. This was undone once
    against the ruling (`5ea6f9730`, 2026-12-13); do not bring it back (owner, 2026-11-26 and 2026-12-15;
    `docs/reference/review.md` → Reviewers edit).
30. **Solve the problem before restricting it:** when an agent's action carries a risk (two writers, a cut-off edit, a
    false claim), write the code that handles it, such as a check on the result, a lane or a commit and re-review.
    Taking the ability away is not a solution (owner, 2026-12-15; with 5 and 6).
31. **A task is complete only when its open items are:** in every agent CLI, finish what is open before ending the turn,
    and end the reply with `UNFIXED: none` or `UNFIXED: <item>; <item>`. Stop holds while an item is `open`; one marked
    `(waiting: <why>)` for the user or `(blocked: <why>)` does not hold, and three unchanged holds let the stop through
    (owner, 2026-12-16 and 2026-12-25; `docs/reference/hooks.md` → Stop hold).
