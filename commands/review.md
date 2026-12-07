---
description: "Run a single-pass static+LLM code review over a lane or branch diff and record the content-addressed verdict"
argument-hint: "[--base <ref>] [--head <ref>] [--level CRITICAL|HIGH+|MEDIUM+|all] [--max-findings N] [--reviewers N] [--focus L,...] [--no-llm] [--fix] [--format text|json|stream]"
disable-model-invocation: true
allowed-tools: Bash(claude-code review *), Bash(claude-code graph *), Bash(rtk git diff *)
---

# /review

```text
/review [--base <ref>] [--head <ref>] [--level CRITICAL|HIGH+|MEDIUM+|all]
        [--max-findings N] [--reviewers N] [--families F,...] [--focus L,...]
        [--no-llm] [--fix] [--final] [--format text|json|stream]

  --base <ref>       base git ref (default: merge-base with main, else HEAD~1)
  --head <ref>       head git ref (default: HEAD)
  --level <bar>      minimum severity: CRITICAL | HIGH+ | MEDIUM+ | all (default: MEDIUM+)
  --max-findings N   cap deduplicated findings returned, 0 = uncapped (default: 10)
  --reviewers N      other-family reviewers (default: 1; auto-bumps to 2 on security paths)
  --families F,...   explicit reviewer families (e.g. gpt,gemini)
  --focus L,...      lenses: correctness, bugs, security, perf, simplify, robustness
  --no-llm           run pure-Go static pre-pass only (~50ms, $0)
  --fix              fix all open findings at or above the level in one batch
  --final            run the one final verification pass after fixes
  --format <fmt>     output format: text | json | stream (default: text)
```

Thin launcher for `skills/evaluate-code/SKILL.md` (`rules/quality.md` -> Completion).

- If `$ARGUMENTS` is `help`, print the usage block above and stop.
- Otherwise run `claude-code review run` with the forwarded flags, never `--fix`: that flag is this command's own
  and `review run` does not take it (defaulting to single-pass static pre-pass + parallel other-family LLM review +
  deduped/capped triage).
- If `--fix` is set and open findings remain, fix them in one batch, record resolutions with
  `claude-code review settle <patch-id> <finding-id> --resolution <res> --reason <why>`, and run one `--final` pass.
- Report the verdict (`SHIP`, `FIX REQUIRED`, or `BLOCK`), open findings with `file:line` citations, and the stamped
  `refs/lanes-review/<patch-id>` ref when `SHIP`.
