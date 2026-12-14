# Handoff template

Written by PreCompact or by hand; the next session of the `agent` CLI in this repo loads it once.

```markdown
<!-- schema: 2 -->
<!-- session: <session id> -->
<!-- repo: <repo> -->
<!-- agent: <claude|codex|copilot|gemini|opencode> -->
<!-- for: <claude|codex|copilot|gemini|opencode> -->
<!-- status: open -->
# Session <session id> handoff

## Task
<first prompt>

## Files
- <edited file>

## Discoveries
- <NOTE or BUG line>

## Recalled
- <recalled note path>
- <guidance section id>

## Spilled (ctxstore on <host>)
- ctx_search:<spill path> (<kind>, <size>)

## Work done
- <sha> <subject>
- <DECISION line>

## Status
- at <sha> 2006-01-02T15:04:05Z
- branch <branch>, 0 uncommitted files
- compaction: <auto|manual>

## Next
- <NEXT line>
- latest request: <latest prompt>
```
