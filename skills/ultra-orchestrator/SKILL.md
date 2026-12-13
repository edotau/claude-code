---
name: ultra-orchestrator
description: >-
  Rotate delegated subagents and proxied IDE/hub turns evenly across Google AI Ultra Claude 5.5 models, verified
  same-tier Databricks models, Antigravity Orchestrator Gemini models, and optional gemini-api fallback via claude-code
  gateway ultra-rotate and /p/ultra-rotate. Use when orchestrating multi-agent tasks or balancing Google AI Ultra and
  Databricks model quotas.
schema: 1
metadata:
  scope: harness
  paths:
    - "internal/gateway/ultra_rotate.go"
    - "internal/gateway/ultra_proxy.go"
    - "internal/gateway/gemini_login.go"
    - "internal/driver/gemini/**"
    - "mods/dag-flow/**"
  version: "1.1.0"
---

# Ultra Orchestrator Rotation

## Purpose

When running under Antigravity's Orchestrator (`Orchestrator (Argon / Carbon / Neon)`) or coordinating multi-agent and
IDE work, rotate load evenly across:

1. **Google AI Ultra `3p` Claude subscription models** (`claude-opus-5-5`, `claude-sonnet-5-5` on `google·agy`, tracked
   by `agy usage --json`'s `"Claude and GPT models"` `3p-5h` / `3p-weekly` bucket).
2. **Verified same-tier Databricks models** (`claude-opus-5-5`, `gpt-6-astra`, `gpt-6-1-sol`, `claude-sonnet-5-5` on
   `--pool databricks`, from `reach.db`) to offset `google·agy` Gemini usage.
3. **Antigravity Orchestrator Gemini models** (`gemini-4-argon`, `gemini-4-carbon`, `gemini-4-neon` on `google·agy`,
   tracked by `gemini-5h` / `gemini-weekly` and down-weighted by `0.5` when `--offset-gemini` is active).
4. **Google API-key fallback (`google·gemini-api`)** — opt-in via `--include-gemini-api`, and auto-enabled whenever
   `google·agy` subscription buckets are exhausted or signed out.

## CLI & TUI Commands

Pick and advance the persisted quota-weighted round-robin (`state/providers/ultra-rotation.json`):

```bash
claude-code gateway ultra-rotate --format json
claude-code gateway ultra-rotate --tier frontier          # frontier (default) | deep | standard
claude-code gateway ultra-rotate --peek                   # preview next slot without advancing state
claude-code gateway ultra-rotate --include-gemini-api     # include google·gemini-api alongside subscription pools
claude-code gateway ultra-rotate --include-databricks=false
```

In interactive Claude Code TUI sessions, `mods/dag-flow` exposes `/ultra-rotate [--peek] [--tier <tier>] [--no-databricks]`.
Live `agy` subscription quota bars (`google·Gemini` and `google·Claude & GPT (3p)`) appear in `claude-code usage` and
in the VS Code / Antigravity IDE **Agents > Usage** panel and status bar.

## Proxy, VS Code Hub, and IDE Picker (`/p/ultra-rotate`)

Because `google·agy` is a CLI-only login, HTTP proxy rotation (`/p/ultra-rotate`) rotates per request across all
verified HTTP upstreams (`databricks` `dev`/`prod`/`qa` + `google·gemini-api`) with automatic cross-wire translation and
multi-hop failover:

- **VS Code & Antigravity IDE Chat Picker:** `claude-code configure vscode --apply` stages the `[ultra-rotate] - Auto`
  tab (`ultra-rotate-frontier`, `ultra-rotate-deep`, `ultra-rotate-standard`).
- **VS Code Hub & Antigravity IDE Launch:**

  ```bash
  claude-code gemini --vscode -p ultra-rotate
  claude-code gemini --ide -p ultra-rotate
  claude-code claude -p ultra-rotate
  ```

## Subagent Dispatch Workflow

1. Query the next rotated slot for the task's tier (`frontier`, `deep`, or `standard`):

   ```bash
   claude-code gateway ultra-rotate --tier frontier --format json
   ```

2. Pass the returned `dispatch_flags` straight to `claude-code agents dispatch`:

   ```bash
   claude-code agents dispatch --agent gemini --provider google --profile agy --model claude-opus-5-5 --effort high -- "<brief>"
   claude-code agents dispatch --agent codex --pool databricks --model gpt-6-astra -- "<brief>"
   ```

3. For parallel multi-brief runs (`claude-code agents dispatch --brief a.yaml --brief b.yaml`, defaulting to
   `--mode goroutines`), call `gateway ultra-rotate` once per brief so sibling leaves spread across `claude_3p`,
   `databricks`, and `gemini` buckets without draining one pool.
4. Weekly-pace protection: when `gemini-weekly` burn runs >5 percentage points ahead of linear 7-day pace (or
   `gemini-5h` < 75%), `ultra-rotate` flags `gemini_over_pace: true` and down-weights `google·agy` Gemini slots to
   `0.15x` so delegated tasks shift onto `claude_3p` and `--pool databricks` (`pi`/`opencode`). Inside Antigravity,
   avoid `invoke_subagent(TypeName: "self", Model: "inherit")` for coding/review leaves; use `agents dispatch`, and pass
   `Model: "flash"` for native `research`/`browser` subagents.
