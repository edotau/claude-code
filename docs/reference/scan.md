# Scan Gate Index (`internal/hooks/scan`)

What is on the deny and ask lists of the `PreToolUse` scan gate (default gate: `auto`). Full deny is the
`settings.json` deny rows (plus each host agent's native deny grants) plus the list compiled into `.hookd`;
a call no entry names is allowed.

| Source | File / Env | A change takes effect |
| --- | --- | --- |
| Gate mode | `SCAN_GATE=auto\|on\|strict\|off` (or `--scan-gate` per agent launch) | On the next tool call |
| Owner's rows | `settings.json` → `permissions.deny`, `ask`, `allow` | On the next tool call |
| Antigravity preset & grants | `~/.gemini/config/config.json` → `.userSettings` (`gemini`) | On the next tool call |
| Copilot preset & URLs | `$COPILOT_HOME/settings.json` + `COPILOT_ALLOW_ALL` (`copilot`) | On the next tool call |
| Codex policy & rules | `$CODEX_HOME/config.toml` + `$CODEX_HOME/rules/*.rules` (`codex`) | On the next tool call |
| OpenCode permissions | `$OPENCODE_CONFIG_DIR/opencode.jsonc` + `OPENCODE_AUTO_APPROVE` (`opencode`) | On the next tool call |
| Compiled list | `internal/assets/settings/deny.json` | After a rebuild and `make install` |

Gate modes (`SCAN_GATE`, alias `CLAUDE_CODE_SCAN_GATE`): `auto` (default) enforces all denies and follows the host
permission preset on asks (relaxing non-explicit asks under Antigravity Turbo, Copilot `allow-all`, Codex
`approval_policy = "never"`, OpenCode `--auto`, or `bypassPermissions`); `on` (`default-gate`)
enforces every deny and ask unconditionally; `strict` emits `force_ask` on Antigravity and OpenCode; `off`
defers completely to the host agent.

Bash deny and ask rows also judge the shell text of the harness code-mode tools
(`run_script`, `ctx_execute`, `ctx_batch`, `run_goroutines`; shell or unset
language only), and an allow row for them is unchanged.

"Built" says whether this build of the scan can apply the entry. Nothing here reaches an agent other than Claude
until the installed `.hookd` holds the scan: `.hookd --describe` then lists `scan` on `PreToolUse`.

## Deny list

| Entry | Stops | Source | From | Built |
| --- | --- | --- | --- | --- |
| `Bash(rm -rf /)` | The call the row names | `settings.json` | owner | yes |
| `Bash(rm -rf ~)` | The call the row names | `settings.json` | owner | yes |
| `Bash(sudo:*)` | The call the row names | `settings.json` | owner | yes |
| `ai-attribution` | A commit with a Claude, Copilot, Codex or Gemini co-author trailer or "Generated with"; a pull request with "Generated with" | compiled rows (8); 0 also in `settings.json` | rules/standing-requirements.md 15 | yes |
| `ai-attribution-comment` | A write to a Go file that adds a comment saying it was written, generated or created by the harness or an AI agent (Claude, Codex, Copilot, Gemini, OpenCode or another) | compiled check | owner, 2026-12-14; rules/standing-requirements.md 15 | yes |
| `stray-comment` | A write to a code file (any language) that adds a comment or docstring other than one line of at most 120 characters directly above a declaration (function, type, class, recipe, top-level key) or the package doc; comments inside blocks, trailing comments and multi-line comments go to memory/ or docs/ | compiled check | owner, 2026-12-14 | yes |
| `read-only` | A call from a read-only dispatch (CLAUDE_CODE_READ_ONLY=1 or permission_mode plan) that edits a file or runs a shell command that writes outside /tmp | compiled check | owner, 2026-12-15 | yes |
| `new-tests` | A write that creates a test file or adds a test function: denied while the code is uncommitted, asked once it is committed | compiled check | rules/standing-requirements.md 3; rules/testing-guidelines.md → New tests wait for the owner | yes |
| `git-branch` | A worktree on a new branch made around claude-code worktree create: git worktree add that creates a branch outside /tmp, or EnterWorktree without a path; the answer says to ask the user where the real branch starts | compiled check | owner, 2026-12-15; rules/standing-requirements.md 28 | yes |

## Ask list

Claude, Antigravity (`gemini`), Copilot (`copilot`), and OpenCode (`opencode`) prompt the owner (`ask`, or
`force_ask` on `gemini`/`opencode` under `SCAN_GATE=strict`). Codex `PreToolUse` hooks reject `ask`, so unrelaxed
asks block there while `SCAN_GATE=auto` relaxes non-explicit asks under `approval_policy = "never"`.

| Entry | Asks before | Source | From | Built |
| --- | --- | --- | --- | --- |
| `Agent(isolation:remote)` | The call the row names | `settings.json` | owner | yes |
| `Edit(**/.credentials.json)` | The call the row names | `settings.json` | owner | yes |
| `Edit(~/.claude/state/vault.db)` | The call the row names | `settings.json` | owner | yes |
| `Edit(~/.ssh/**)` | The call the row names | `settings.json` | owner | yes |
| `Read(~/.ssh/id_*)` | The call the row names | `settings.json` | owner | yes |
| `restriction-guard` | An edit that adds a deny or ask row to settings.json or the seed template, and any edit to the gate's own code | compiled check | owner, 2026-12-08 | yes |
| `new-tests` | A write that creates a test file or adds a test function: denied while the code is uncommitted, asked once it is committed | compiled check | rules/standing-requirements.md 3; rules/testing-guidelines.md → New tests wait for the owner | yes |

## Allow list

A compiled allow is answered to every agent and comes before any ask; deny still wins.

| Entry | Allows | Source | From | Built |
| --- | --- | --- | --- | --- |
| `Bash(claude-code *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(git diff *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(git grep *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(go *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(gofmt -l *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(make *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(rtk *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(scp *)` | The call the row names | `settings.json` | owner | yes |
| `Bash(ssh *)` | The call the row names | `settings.json` | owner | yes |
| `Edit` | The call the row names | `settings.json` | owner | yes |
| `Read` | The call the row names | `settings.json` | owner | yes |
| `WebFetch` | The call the row names | `settings.json` | owner | yes |
| `Write` | The call the row names | `settings.json` | owner | yes |
| `tmp` | A read, a write or a Bash command that stays inside /tmp (or /private/tmp) | compiled check | owner, 2026-12-09 | yes |

## Proposed

Drafts. The scan applies none of them until the owner moves one into `deny`.

| Entry | Would stop | From | Verdict |
| --- | --- | --- | --- |
| `test-name` | Creating a *_test.go not named after an existing source file | docs/reference/testing.md → Test file names | deny |
| `leaf-go-test` | go test from a subagent or a linked worktree | docs/reference/testing.md → Several worktrees | deny |
| `test-sleep` | Adding time.Sleep( to a test file | docs/reference/testing.md → What every test must satisfy | deny |
| `test-exec` | Adding exec.Command( to a test file | docs/reference/testing.md → What every test must satisfy | deny |
| `test-os` | A single-OS test file, or //go:build in a test file | docs/reference/testing.md → What every test must satisfy | deny |
| `test-lines` | A test file over 1500 lines | docs/reference/testing.md → What every test must satisfy | deny |
| `test-skip` | Adding t.Skip, t.Skipf or t.SkipNow | docs/reference/testing.md → Triaging a failing test | ask |
| `test-delete` | rm or git rm of a test file | docs/reference/testing.md → Triaging a failing test | ask |
| `import-upward` | A Go file importing a package from a higher layer | rules/quality.md → Code Quality Checklist | deny |
| `blank-import` | Adding a blank import of a local package | rules/quality.md → Code Quality Checklist | deny |
| `package-name` | A new package directory whose name is already taken | rules/quality.md → Code Quality Checklist | deny |
| `credential-shape` | Adding a string with a vendor token prefix to any file | rules/quality.md → Code Quality Checklist | deny |
| `shim` | Adding a Deprecated: comment under internal/ | rules/quality.md → Rules 3 | deny |
| `lint-suppress` | Adding nolint, noqa, ts-ignore and the like | rules/quality.md → Lint | ask |
| `binaries` | A file under a cmd/<name>/ other than the three binaries | rules/standing-requirements.md 8 | deny |
| `file-name` | <pkg>/<pkg>_x.go, or a .go name with two or more underscores | rules/standing-requirements.md 10 | deny |
| `retired-name` | A path segment named secrets | rules/standing-requirements.md 14 | deny |
| `plan-name` | A file in the plans directory not named YYYY-MM-DD-<slug>.md | rules/standing-requirements.md 16 and 17 | deny |

## Limits

- The checks read file-edit calls (including Claude, Antigravity, Copilot, OpenCode, and Codex `apply_patch`)
  and shell command text. A file written indirectly by a shell command is not seen.
- A row sees the command text only: a footer in a message file (`git commit -F`) passes.
- A broken `settings.json` or a scan past its deadline gives no verdict, and the agent's own mode decides.
