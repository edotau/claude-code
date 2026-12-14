# Hand-back template

Written by subagents; read by SubagentStop and the parent agent.

```json
{
  "status": "DONE",
  "summary": "<what was done>",
  "files": [
    "<path>"
  ],
  "verify": [
    "<command> -> <result>"
  ],
  "unfixed": [],
  "needs_owns": [
    "<path outside owns>"
  ],
  "changes": [
    {
      "file": "<path>",
      "line": 1,
      "what": "<edit>",
      "assumption": "<why it is safe>"
    }
  ],
  "subtree_index": [
    {
      "path": "<dir>",
      "summary": "<what it does>",
      "interface": [
        "[file:symbol]"
      ]
    }
  ]
}
```
