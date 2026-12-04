# Databricks errors: symptom to command

Find the symptom, run the command, read the cause. All `claude-code` verbs: `claude-code <verb> -h`.

| Symptom | Likely cause | Run |
| --- | --- | --- |
| 401 or 403 on every call | Token expired, user login dead, or the wrong identity | `claude-code doctor`, then `claude-code databricks check --profile <p>` |
| 401 and the status line shows `login:<profile>` | The user login is dead; a paired service principal still covers headless runs | `claude-code databricks login --profile <p>`; over SSH `claude-code --remote <host> databricks login --profile <p>` |
| 401 "Invalid API key" with a `req_011…` request id | The session sent its proxy token straight to api.anthropic.com: its base URL is no longer the proxy | Relaunch with `claude-code --profile <p>`; `resolve --proxy` now refuses such a caller and names the host |
| 401 only in headless runs | Service-principal secret missing or rejected | `claude-code doctor` (`source=` on the row), then `claude-code vault set` |
| 401 and doctor shows `source=env <NAME>` | An env var shadows the vault entry | Unset the variable, or fix its value |
| 403 on one endpoint only | The identity lacks permission on that endpoint | Ask the workspace owner; not a harness fault |
| 404 or `ENDPOINT_NOT_FOUND` | Model dropped or renamed in that workspace | `claude-code models discover --profile <p> --apply --verify`, then pick a served id |
| 400 "This endpoint <id> is deprecated" | The endpoint is retired | The proxy drops it from menus and the auto pool at the first such reply; `models discover --profile <p> --apply --verify` sweeps the rest; `--undrop <id> --apply` lifts it (a model Databricks re-enables stays dropped until then) |
| 429 | Rate limit or quota on the workspace | The proxy cools that provider for `Retry-After` (30 s default, 5 min cap) and moves on; `claude-code gateway proxy --status` |
| 503 or 502 | Endpoint scaling or workspace outage | Token mint and listing try 3 times: backoff from 500 ms with full jitter, capped at 4 s, `Retry-After` honoured up to 8 s; model traffic fails over through the proxy |
| 400 "context length", "maximum context length", `context_length_exceeded` | Prompt over the model's window | The proxy rewrites it into the form agents compact on; if the agent cannot compact, pick a larger window (see wires.md) |
| 400 on `anthropic-beta` | Rejected beta flag | See [wires.md](wires.md#known-gotchas) |
| 400 on `store` | GPT chat-wire incompatibility | See [wires.md](wires.md#known-gotchas) |
| "stream disconnected" | Endpoint failed mid-stream (`broken`) | Run the streamed probe below |
| Model prints raw tool-call markup as text | Known for one open-weights model on the chat wire | `claude-code models discover --drop <id> --apply` so no pool picks it; `--undrop` later |
| Slow first token | Cold or scaled-to-zero endpoint, long prompt, or a busy pool | Retry once; `claude-code gateway resolve all --model auto --all-profiles` shows the pool and held rows |
| "model not served" at launch | Fresh listing lacks the name | `claude-code gateway resolve <agent> --model <m> --profile <p>`; `--fallback pin\|agents\|all` to fall back |

## Streamed probe

Run `claude-code databricks check <id> --profile <p>`, or
`claude-code models discover --profile <p> --apply --verify`; if `broken`, drop the id with
`claude-code models discover --drop <id> --apply`.

After any fix, confirm with a streamed `claude-code agents dispatch`, not `curl`.
