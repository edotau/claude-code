---
name: web-explorer
description: >-
  Search the public web and read pages through `internal/tools/web`: Tavily search and a size-capped page fetch with
  HTML-to-text extraction. Use for "search online", "latest version of X", a pasted URL, or "read this page". Not for
  repository code or login-gated pages.
schema: 1
metadata:
  scope: global
  paths:
    - "internal/tools/web/**"
    - "skills/web-explorer/**"
  version: "1.0.0"
---

# Web explorer

Training data goes stale: search for a version, price or date rather than guess it.

## What exists

| Piece | Where | Needs |
| --- | --- | --- |
| Search: Tavily over HTTPS | `web.Client.Search` in `internal/tools/web/search.go` | Vault secret `TAVILY_API_KEY` |
| Read: one GET, HTML to text | `web.Fetch` in `internal/tools/web/fetch.go` | Nothing |

- `Search` takes a query plus optional `MaxResults` (default 5), `Topic` (default `general`), `Depth` (default `basic`),
  `IncludeDomains`, `ExcludeDomains` and `IncludeAnswer`. It returns ranked hits (`Title`, `URL`, `Content`, `Score`,
  `Published`) and an optional answer. An empty key or query is an error; there is no fallback search engine.
- `Fetch` accepts only `http` and `https` URLs, caps the body at 2 MiB, rejects unsupported content types, and returns
  a `Page` with `Title`, `Content` and `Truncated`. A non-2xx status is an error.
- The credential is named `TAVILY_API_KEY`; the capability `cli:websearch` in `internal/assets/capabilities` declares
  it. Store it with `claude-code vault set` and never print it or paste it into chat. A leaf without the key reports
  the name to the main session and does not answer from memory as if it had searched.

## Method

1. Write the query with the names and terms the page uses, plus exact versions and the year; one fact per query,
   under 400 characters.
2. Narrow before widening: a domain filter (retry without it on a miss) beats a bigger result count. Use 5 results for
   a fact check, 8 to 10 for a survey, 2 to 3 for an official page.
3. A snippet cut mid-sentence is a lead. Fetch the page before quoting a number or date from it.
4. Prefer primary sources (vendor docs, release notes, changelogs, standards bodies). Confirm releases and official
   figures on the official domain, not a blog or aggregator.
5. Check dates: an undated or old snippet cannot confirm "latest" or "still true".
6. Count independent sources, not results. Two agreeing independent sources settle a fact. If sources conflict,
   report both with URL and date.
7. Cite each relayed fact as title and URL, and say which pages were not read.
8. About three reformulations per question (synonym, official name, drop a noisy term), more while results improve.
9. For a tool you can run, `go doc` or `<cli> -h` come before the web.

## Left out (not built yet)

- The `claude-code network websearch` verb: the binary has no `network` command, so cite no command line for search or
  extract. The capability entry names it for when it exists.
- An MCP server for search or extract: none is registered in this lane; the only MCP capability is `mcp:graph`.
- Crawl and site-map calls, and an in-browser fallback for pages that need JavaScript.
