# Verify before claiming done

problem-solving Step 5's gate chain: the iron law, the ordered gates, the bounded loop.

## Iron Law

Before claiming completion, run the verification command, read the output, then claim. Stale results from earlier in
the session don't count.

```text
IDENTIFY → RUN → READ output → VERIFY success → CLAIM
```

## Gate Sequence

Order and owners: `rules/quality.md` → Verification Order. These report labels follow that order.

1. **FORMAT/LINT:** `claude-code agents lint <files>`; fix yours with `claude-code agents format --path <files>`.
2. **LIVE CHECK:** exercise the changed runnable flow on real input; say when not applicable.
3. **REVIEW LOOP:** the lane or collector review, including simplify in round 1.
4. **LAND / SCOPED TESTS:** the one run at `worktree land`, before the fast-forward; leaves run no tests.
5. **FINAL PASS:** main's pre-push build, suite, security/auth checks and diff review.

## Gate Loop

Iterate Gate 1 and the relevant live check while fixing failures minimally. Gate 3 precedes landing and Gate 4;
Gate 5 belongs before a push. Retry bounds and redesign: `../SKILL.md` → Step 5; review stops belong to
`quality.md` → Completion. A leaf reports its checks and hands off the remaining gates, never claims them passed.

Per-gate fixes:

- **Format/lint:** fix the flagged lines and re-run.
- **Live check:** trace the observed failure before changing code.
- **Review:** resolve findings under the caller's fix bar.
- **Scoped tests:** trace failures under `rules/testing-guidelines.md` → TEST.
- **Final pass:** trace the failure to its package, fix minimally, then repeat the relevant gates.

## Static checks and guard rules

- **Static vs test calls:** `rtk make lint` and `agents diff --check` only check. A leaf checks its owned files in one
  static call (`--gates lint,complexity`), then fixes them with `claude-code agents format --path <files>`; unflagged
  `agents diff --check` runs `go build ./...` and package tests (land test run only).
- **Main-session targets:** `make format`, `audit` and `install` belong to the main session (`safety-scan` denies agents
  `audit`). Audits run automatically after land on the lane's rebased HEAD plus landed diff, and at session end on main.
- **No suppression:** never silence a checker (`noqa`, `type: ignore`, `pylint: disable`, wrappers); refactor to pass
  (`safety-scan` asks in main, denies agents). Only main may ask the owner for a rare exception.
- **Independent IDE checks:** `mcp__ide__getDiagnostics` is independent when exposed; never claim an IDE check from CLI
  lint alone, and identify pre-existing findings. Keep development checks to touched packages.
- **Enforcement split:** steps 1, 2 and 4 are prose-enforced. `safety-scan` rewrites supported Claude leaf test commands
  to `claude-code agents lint`, denies other leaf test commands, adds static gates to gate-less `agents diff --check`
  or blocks it, and blocks `agents lint --recursive`; other hooks format at Stop and advise on review.
- **Exit codes:** report steps run and skipped; judge the command's own exit code (`set -o pipefail`), never `| tail`.

## Report Format

Report the outcome, commands/checks actually run, their exit status, and concrete limitations in plain prose or a
concise check/result table (`notes.md`). Omit gate numbers and iteration counters from the user-facing
report.

## Escalation

Never skip a failing gate without documenting why. Migration needed → stop and ask the user to run it manually.

## Claim Discipline

**If you haven't run the verification command in *this* message, you cannot claim it passes.** Stale output, "should
work now", "I'm confident", "the linter passed" and an agent's own success report are non-evidence; verify a
subagent's work from the VCS diff.

| Claim | Requires |
| --- | --- |
| Bug fixed | The original symptom re-tested — not "code changed, assumed fixed" |
| Agent completed | VCS diff showing the changes |
| Requirements met | Line-by-line checklist — tests passing is not it |

**STOP** on "should"/"probably"/"seems to", or satisfaction voiced before verification ("Done!", "Perfect!"),
including paraphrases.
