# Map and crawl

Map lists the URLs of a site; crawl follows links and returns page content. Both are `tvly` (vendor client)
commands, and `tvly` was not installed where this skill was written, so check `command -v tvly` and run
`tvly map --help` and `tvly crawl --help` before using a flag below. Without `tvly`, fetch known pages one by one
with `web.Fetch`, following links yourself, and keep to the same limits. The credential rule is in
[SKILL.md](../SKILL.md#ladder).

## Map first

- When the site is known but the page is not, map with `--instructions` describing the page you want, then fetch the
  one or two matches. That is far cheaper than a crawl. The map also shows the paths to give `--select-paths`.
- A map starts one level deep. Raise `--max-depth` only when the page is buried, and keep a `--limit`. Map a docs or
  blog subdomain rather than the home page.

```bash
tvly map https://go.dev/doc/ --instructions 'tutorials' --limit 20 --select-paths '/doc/.*'
```

## Crawl small and focused

- Always set `--limit` (about 20) and `--instructions`; an unfocused crawl floods context and runs long.
- Start at `--max-depth 1`: each level multiplies pages and time. Widen only if needed pages are missing.
- `--chunks-per-source` (1 to 5, needs `--instructions`) returns the relevant parts of each page instead of all of it.
- Aim at one section with `--select-paths` (comma-separated regexes such as `/docs/.*`) and drop noise with
  `--exclude-paths '/blog/,/archive/'`. Keep external links off, which is the default.

```bash
tvly crawl https://go.dev/doc/ --max-depth 1 --limit 20 --select-paths '/doc/.*' \
  --instructions 'install instructions' --chunks-per-source 1 --output-dir <scratch>/crawl
```

## Read or save

- To answer a question, crawl focused and chunked, then read selectively.
- To keep a section, leave out `--chunks-per-source` and use `--output-dir` (one Markdown file per page), then read
  the files you need. `-o <file>` saves the whole JSON response.
- Check `failed_results` after every crawl. Retry those pages with `tvly extract --extract-depth advanced` and tell the
  user about any part of the section that could not be read.
- Quote every URL in the shell: `?` and `&` are special characters.
- Crawls load the target site. Do not repeat one on the same section, and do not widen limits to get around a miss.
