---
name: using-git-worktrees
description: >-
  Worktree commands, collection, landing, cleanup and shared-checkout coordination. Use for "git worktree",
  "parallel branches", "isolated workspace", "work on two branches" and "worktree cleanup".
metadata:
  scope: harness
  paths: "internal/dev/worktree/**"
---

# Using Git Worktrees

Tree selection and lifecycle: [Git and Worktrees](../../rules/harness/workflow-tree.md#worktrees).

## Verbs

Check `claude-code worktree <verb> -h`.

| Verb | Use |
| --- | --- |
| `create <name>` | Create or reuse `~/worktrees/<repo>/<name>`; `--branch <b>` names the branch (base follows `worktree.baseRef` or collector `HEAD`). |
| `list` | Inspect status, overlaps and cleanup commands; `--format json` for structured output. |
| `gate` | Inspect verification; `--dir`, `--scope`, `--lint-check`, `--format json`; `--run` executes. |
| `commit` | Named files; `-m <msg>` or `--type <t>`; `--task <id>`, `--plan <file>`, `--list`, `--dry-run`. |
| `collapse <collector> <lane>...` | Collect finished lanes; `--dry-run` previews. |
| `land <lane>` | Land commits, queue head test; flags below. |
| `clean <name>` | Remove an eligible worktree or kept branch; `--dry-run` previews; `--force` discards work. |
| `clean-all` | Preview eligible worktrees; `--yes` applies, `--dry-run` overrides it. |
| `base <ref>` / `base --clear` | Pin or clear the status-line diff base. |
| `pr`, `checks`, `comment` | Origin-host PR and CI operations; use each subcommand's help. |

`commit --type <t>` supplies the Conventional type when `-m` is omitted; the named task supplies the subject.
`land` flags: `--drain`, `--verify <cmd>`, `--full-verify`, `--target <branch>`, `--dry-run`,
`--resolve-agent <agent>`, `--resume`, `--no-clean`, `--no-verify` (skips gate, ledger and head-test queue).

`create` and native `EnterWorktree` share environment seeding: Python overlays redirect editable imports to lane
source, falling back to symlinks. `.env` is copied only to an absent, ignored destination. Existing and resumed
worktrees are not reseeded. From a primary checkout `create` uses `worktree.baseRef` (`head` for the working-head
policy; default `fresh` may use `origin/HEAD`); from a linked collector it uses that collector's `HEAD`.
Implementation: `internal/dev/worktree/{seed,venvoverlay}.go`.

## The lane protocol

Follow [Worktrees](../../rules/harness/workflow-tree.md#worktrees) for creation, the lane gate, landing and commit
authorization.

`collapse` cherry-picks lane commits and runs build/vet, not tests; the collector gets one review for all its lanes.
It removes only a fully collected, unchanged, clean, idle lane; a failed pick is rolled back in the collector.

### Land: effects and recovery

Sign-off: `rules/standards/testing-guidelines.md` → Head test.

`land` pins the primary branch and both heads, rebases in the collector and verifies the rebased tree. `--target`
requires the primary checkout's current branch. `--verify` overrides gate detection (`internal/dev/worktree/gate.go`)
and, like `--full-verify`, skips the separate head-test queue; do not pass a static-only `--verify` when the head test
is required.

- Rebase conflict: resolve in the lane and retry; `--resolve-agent <agent>` delegates resolution,
  `--resume` reattaches to it.
- Moved target or busy lane: inspect the reported state before retrying; promotion rechecks heads and liveness.
- Dirty local overlap: a landed path with someone's uncommitted edits keeps them, 3-way merged on top; the land
  names the path and its holder. Resolve any conflict markers, preserving both sides' intent; a live holder is
  coordinated with, an inactive one's edits are inherited (R38).
- Head test failure: the lane's commits stay landed; the red run names the culprit lane and messages its session; fix
  in new commits on the head (a repair leaf for tests, R29).
- Successful land removes the lane directory and keeps its branch (normally `worktree-<name>`);
  `worktree clean <name>` deletes the kept branch after verifying its diff is in `HEAD`.
  `--no-clean` keeps the directory.

### Push and Mac check

A push to `origin main` needs a green full build (`macOS`, `GOOS=linux` build, `GOOS=windows` vet) and `make audit`
first, pushing the newest head that passed (`claude-code worktree checks --passed`). After pushing, run `make install`
and live-check on the Mac (the required check; WSL sync is periodic per R19). Run `make install` after pulls.

`clean` checks ownership, locks, liveness and whether the diff is in `HEAD`; ancestry alone is not required.
A lane the ledger shows collapsed or landed at its current head passes without `--force`; a later lane commit refuses.
Discard authorization: `rules/standards/principles.md` → Communication.

### Hook enforcement vs. policy

Hooks and registered events: `internal/platform/settings/hookspec.go`.
Claim notices: [shared-checkout.md](references/shared-checkout.md). Dispatch and receipt checks:
`docs/reference/hook-details.md` and `docs/reference/hook-details-state.md`. Policy remains in the Git rule.

Manual creation and dev-server setup: [manual-worktrees.md](references/manual-worktrees.md).

## Gotchas

- Flags precede names; `commit` also accepts interspersed flags, so put flags first elsewhere.
- Use the directory basename (`agent-<id>`), not the branch (`worktree-agent-<id>`), because verbs take worktree names.
- A change you did not make is the owner's, because one checkout is shared: `rules/harness/workflow-tree.md` →
  Shared checkout.
- `collapse` and `land` are not commit-free; `land` commits dirty lane files, so retain the diff
  under a no-commits hold.
- A `land --dry-run` preview runs no verification, so it does not prove landing will pass.
- `clean --force` acts on an existing worktree, not a branch-only remainder; it still refuses main, locks or active use.
- Native `worktree-remove` uses safe branch deletion; it lacks `clean`'s landed-diff check, so prefer `clean`.
- Hooks cover their registered tools and events, not every filesystem write; policy stays in the Git rule.
