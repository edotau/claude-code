# Failures

| Symptom | Cause | Next step |
| --- | --- | --- |
| Key/auth error | Missing or wrong `TAVILY_API_KEY` | Stop; follow `SKILL.md` → Ladder key setup |
| Network error or timeout | Transient | Retry once; if it fails again, report it |
| Empty/irrelevant results | Weak query | Follow `SKILL.md` → Write the query and Know when to stop |
| `403`, bot-protection page | Site blocks automated clients | Retry once with `tvly extract --extract-depth advanced`; then Chrome `get_page_text` (Claude); then report |
| `429` or rate-limit text | Too many calls to the site or to Tavily | Wait, cut the URL list, never loop-retry; keyless `tvly` is capped, so use the vault key |
| Empty extract or only a nav shell | JavaScript-only page | `--extract-depth advanced`, then Chrome (Claude) |
| Content cut near the needed fact | `--query` chunking | Re-extract without `--query` and read the saved file |
| Table content missing | Basic extraction | `--extract-depth advanced` |
| Login wall, paywall, 401 | Private content | Stop; use `gh` or an authenticated MCP, or ask the user |
| robots.txt disallows | Site opted out | Do not fetch around it; ask for an API or permission |
| Internal address refused | `localhost`, `192.168.x.x` | Use curl for a server you own |
| `tvly` exit code | 2 bad input, 3 auth, 4 API error | Fix the input; code 3 means the key |

- Browser failures: follow `skills/network-browser/SKILL.md`. Claude-in-Chrome uses its extension/native-messaging
  host; WSL's `chrome-devtools` MCP uses CDP (check port 9222 only for that CDP route).
- Direct data links (CSV, JSON, PDF): `rtk curl -sSL -o <file> <url>`. Never retry a block with spoofing, proxy rotation
  or CAPTCHA solving.
