---
name: ultra-orchestrator
description: >-
  Rotate delegated subagents evenly across Google AI Ultra Claude 5.5 models, verified same-tier Databricks models, and
  Antigravity Orchestrator Gemini models via claude-code gateway ultra-rotate. Use when orchestrating multi-agent tasks
  under Antigravity Orchestrator or balancing Google AI Ultra and Databricks model quotas.
schema: 1
metadata:
  scope: harness
  paths:
    - "internal/gateway/ultra_rotate.go"
    - "internal/gateway/gemini_login.go"
    - "internal/driver/gemini/**"
    - "mods/dag-flow/**"
  version: "1.0.0"
---

# Ultra Orchestrator Rotation

## Purpose

When running under Antigravity's Orchestrator (`Orchestrator (Argon / Carbon / Neon)`) or coordinating multi-agent work,
rotate delegated tasks evenly across:

1. **Google AI Ultra `3p` Claude subscription models** (`claude-opus-5-5`, `claude-sonnet-5-5` on `google·agy`, tracked
   by `agy usage --json`'s `"Claude and GPT models"` `3p-5h` / `3p-weekly` bucket).
2. **Verified same-tier Databricks models** (`claude-opus-5-5`, `gpt-6-astra`, `gpt-6-1-sol`, `claude-sonnet-5-5` on
   `--pool databricks`, from `reach.db`) to offset `google·agy` Gemini usage.
3. **Antigravity Orchestrator Gemini models** (`gemini-4-argon`, `gemini-4-carbon`, `gemini-4-neon` on `google·agy`,
   tracked by `gemini-5h` / `gemini-weekly` and down-weighted by `0.5` when `--offset-gemini` is active).

## Commands

Pick and advance the persisted quota-weighted round-robin (`state/providers/ultra-rotation.json`):

```bash
claude-code gateway ultra-rotate --format json
claude-code gateway ultra-rotate --tier frontier    # frontier (default) | deep | standard
claude-code gateway ultra-rotate --peek             # preview next slot without advancing state
claude-code gateway ultra-rotate --include-databricks=false
```

In interactive Claude Code TUI sessions, `mods/dag-flow` exposes `/ultra-rotate [--peek] [--tier <tier>] [--no-databricks]`.

## Dispatch workflow

1. Query the next rotated slot for the task's tier (`frontier` for architecture/complex edits and cross-family review,
   `deep` for standard implementation, `standard` for lightweight edits):

   ```bash
   claude-code gateway ultra-rotate --tier frontier --format json
   ```

2. Pass the returned `dispatch_flags` straight to `claude-code agents dispatch`:

   ```bash
   # Example claude_3p slot returned by ultra-rotate:
   claude-code agents dispatch --agent gemini --provider google --profile agy --model claude-opus-5-5 --effort high -- "<brief>"

   # Example databricks offset slot returned by ultra-rotate:
   claude-code agents dispatch --agent codex --pool databricks --model gpt-6-astra -- "<brief>"
   ```

3. For parallel multi-brief runs (`claude-code agents dispatch --brief a.yaml --brief b.yaml`, which defaults to
   `--mode goroutines`), call `gateway ultra-rotate` once per brief when assigning distinct `route:` blocks so sibling
   leaves spread evenly across `claude_3p`, `databricks`, and `gemini` buckets without draining a single quota pool.
