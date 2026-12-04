# Failures

| Symptom | Likely cause | Next step |
| --- | --- | --- |
| Key or auth error | `TAVILY_API_KEY` missing or wrong | Stop; set the vault secret as in SKILL.md, Ladder |
| Network error or timeout | Transient | Retry once; if it fails again, report it |
| Empty or irrelevant results | Weak query | SKILL.md, Write the query; then Know when to stop |
| `403` or a bot-protection page | The site blocks bots | Retry once with deeper extraction, then a browser |
| `429` or rate-limit text | Too many calls to the site or to Tavily | Wait, shorten the URL list, never loop-retry |
| Empty page or only a navigation shell | Content needs JavaScript | Deeper extraction, then a browser |
| Content cut near the needed fact | A size cap or `--query` chunking | Fetch again without chunking |
| Table content missing | Basic extraction drops tables | Deeper extraction (`tvly extract --extract-depth advanced`) |
| Login wall, paywall, `401` | Private content | Stop; use `gh` or an authenticated tool, or ask the user |
| robots.txt disallows | The site opted out | Do not fetch around it; ask for an API or permission |
| Local or internal address | Not public web | Use `curl` for a server you own |
| `web.Fetch` "unsupported url" | Not `http` or `https` | Fix the scheme; other schemes are not fetched |
| `web.Fetch` content type error | Binary type (image, archive) | Download it to a file instead |
| `tvly` exit code 2, 3, 4 | Bad input, auth, API error | Fix the input; 3 means the key |

- `web.Fetch` returns an error for any non-2xx status and the message includes the status code; `Search` errors name
  the Tavily status and the first 256 characters of its reply.
- Browser failures: `skills/network-browser/SKILL.md` lists browsers and how links open. A Chrome DevTools port check
  (default 9222) applies only to the DevTools route.
- Direct data links (CSV, JSON, PDF): `rtk curl -sSL -o <file> <url>`.
- Never retry a block with spoofing, proxy rotation or CAPTCHA solving.
