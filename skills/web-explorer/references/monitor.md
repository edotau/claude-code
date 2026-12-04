# Monitor

Use for "watch", "track" or "alert me when X changes": turn the watch into a search or fetch that can run again
unchanged, run it once and save the baseline. Nothing schedules itself; start a scheduler only when the user asks, and
point it at the monitor folder. A one-time lookup is a plain search; a table is [list.md](list.md); a report is
[research.md](research.md).

## Pick the kind

| You have | Kind | What "changed" means |
| --- | --- | --- |
| A topic, pages not known yet | search | A result URL not in the previous snapshot |
| One or more known URLs | fetch | The hash of the page's extracted text changed |

Search suits mentions, news and jobs; fetch suits pricing, changelog, docs and status pages.

## Steps

1. Write the query or URL list so the next run can reuse it verbatim: no dates and no "latest" (the snapshot decides
   what is new).
2. Write the change rule in one sentence. Search: a new URL is the alert; a URL missing this run is not (a page that
   could not be fetched is left out). Fetch: a changed hash is the alert, and the alert quotes the part the user cares
   about (the price, the version), not the whole page.
3. Name a cadence: the user's, else daily for news and changelogs and weekly for slow pages, and say which you chose.
4. Run it once (`web.Client.Search` with the query, or `web.Fetch` per URL; a date filter when recency matters). If
   the results are the wrong kind, fix the query and rerun before saving. A failed run leaves `snapshot.json` as it
   was.
5. Save the monitor and the snapshot. Each later run reads the monitor, repeats the search or fetch, reports only what
   the change rule flags, and replaces `snapshot.json`.

A changed query or URL list is a new monitor with a new folder and baseline. Create `monitors/{name}/` in the working
directory (name in sentence case, 3 to 6 words, letters, numbers and single spaces; quote it in the shell).

## Files

`monitors/{name}/monitor.md`:

```markdown
# {Name}

- Cadence: {daily | weekly on Monday | the schedule the user asked for}
- Kind: search | fetch
- Query: {the query, for a search}
- URLs: {one per line, for a fetch}
- Alert when: {the change rule}
- Snapshot: snapshot.json

## Run again

Read this file, run the same search or fetch, compare with snapshot.json using the alert rule, report only the
changes, then replace snapshot.json. If the run fails, report that and keep the snapshot.
```

`monitors/{name}/snapshot.json`:

```json
{
  "ran_at": "YYYY-MM-DD",
  "kind": "search",
  "query": "",
  "items": [{ "url": "", "title": "", "snippet": "" }]
}
```

For a fetch store `pages` instead of `items`: `url`, `sha256` of the extracted text, and a short excerpt of the
watched part.

In the reply give the cadence, the query or URLs, the alert rule, the folder path, and what the baseline already shows.
