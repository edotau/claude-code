# AI Functions and one-shot serverless compute

SQL AI Functions (`ai_decide`, `ai_classify`, `ai_extract`, `ai_parse_document`, `ai_prep_search`) run on a SQL
warehouse through `claude-code databricks sql`; Python or SQL scripts run once on serverless jobs compute through
`claude-code databricks run`. Both verbs mint the workspace token in memory from the vault (`-p dev|qa|prod`) and
write no config file. Never write real workspace hostnames; use `<workspace host>` and `<catalog>.<schema>`.

`ai_query` reaches only the Databricks-provided `system.ai` gateway services, never a service you create, and applies
usage tracking alone (no rate limits, guardrails, inference tables or fallbacks); `ai_query` on a `databricks-<id>`
serving endpoint is the route our dbt models use.

## `claude-code databricks sql`

```bash
claude-code databricks sql "select current_user()" -p dev
claude-code databricks sql --file labels.sql --param model=qwen --limit 500 --format json -p dev
claude-code databricks sql "select * from <catalog>.<schema>.t where id = :id" --param id=42 --warehouse <id>
```

- Warehouse pick when `--warehouse` is absent (`/api/2.0/sql/warehouses`): running serverless, then running `PRO`,
  then any serverless or `PRO`, then the first listed. AI Functions are not available on SQL Classic warehouses.
- Statement Execution (`/api/2.0/sql/statements`) runs with `disposition: INLINE`, `format: JSON_ARRAY` and a 30 s
  wait, then polls every 1 s until `SUCCEEDED`, `FAILED`, `CANCELED` or `CLOSED`. Only the first inline chunk is
  returned; `truncated: true` means `--limit` or the chunk boundary cut rows, so aggregate in SQL or materialize.
- `--param k=v` binds `:k` as a named parameter; values are never spliced into the statement text.

## `ai_decide` as an Open-Jev teacher

`ai_decide(state, questions, options => map('version', '2.0'))` (Beta) answers several questions over one `state` in a
single inference. Its three question types are the same ones Open-Jev System One serves at `127.0.0.1:11401`
(`/v1/systemone`, `docs/reference/system-one.md`), so it can label a calibration set for a local question contract:

| Jev type | `ai_decide` criteria | Answer fields |
| --- | --- | --- |
| `noul` | optional `{"true": ..., "false": ...}` | `probability` |
| `choice` | required map of 1–255 `label -> description` | `choice`, `probabilities`, `confidence` |
| `score` | required ordered array of 2–10 descriptions | `score` (probability-weighted index), `probabilities` |

- `state` is a `VARIANT` array of content parts: `{"type":"text","text":...}`, `{"type":"json","data":...}`, or
  `{"type":"image","file":<FILE>}` built with `to_variant_object` (a JSON string path is not a `FILE`).
- Copy the question's `what` / `not_for` / `examples` text from `internal/assets/decisions/defaults.json` into
  `instructions` and `criteria`, so teacher labels and the local Jev contract judge the same thing.
- Calibration pattern: label once into Delta, then compare the Jev answer per row and pick the threshold from the
  joined table (reliability bins, precision at the chosen cut), never from a single run.

```sql
CREATE OR REPLACE TABLE <catalog>.<schema>.jev_teacher AS
SELECT id, ai_decide(
  state => to_variant_object(array(to_variant_object(named_struct('type', 'text', 'text', body)))),
  questions => parse_json('{"needs_review": {"type": "noul",
    "instructions": "<what>", "criteria": {"true": "<examples>", "false": "<not_for>"}}}'),
  options => map('version', '2.0')) AS d
FROM <catalog>.<schema>.samples;

SELECT floor(d:response:answers:needs_review:probability::DOUBLE * 10) / 10 AS bin, count(*) AS n
FROM <catalog>.<schema>.jev_teacher
WHERE is_variant_null(d:error_message)
GROUP BY 1 ORDER BY 1;
```

## `ai_classify` and `ai_extract` v2.1

- Pin `map('version', '2.1')`; the default version depends on input types and can fall back to v1.
- v2.1 wraps every label and every scalar leaf in an object with `value`: read
  `r:response[0].value::STRING` (classify) and `r:response:total_amount:value::DECIMAL(12,2)` (extract).
- `'enableConfidenceScores', 'true'` adds `confidence_score` (0–1) per label or field; `ai_classify` also takes
  `'enableRationales'`, `ai_extract` takes `'enableCitations'` and `'mode', 'precision'`.
- `error_message` is a JSON null on success, which SQL `IS NULL` does not match: filter with
  `is_variant_null(r:error_message)` (or `r:error_message::STRING IS NULL`).

```sql
SELECT id,
       r:response[0].value::STRING AS label,
       r:response[0].confidence_score::DOUBLE AS conf
FROM (SELECT id, ai_classify(body, '["bug", "feature", "question"]',
        map('version', '2.1', 'enableConfidenceScores', 'true')) AS r
      FROM <catalog>.<schema>.tickets)
WHERE is_variant_null(r:error_message);
```

## Documents: `ai_parse_document` v2.0 -> `ai_prep_search`

- `ai_parse_document(content, map('version', '2.0'))` over `read_files(..., format => 'binaryFile')`; keep rows where
  `is_variant_null(parsed:error_status)` and pass the whole parsed `VARIANT` to `ai_extract`, `ai_classify` or
  `ai_prep_search` so layout and provenance survive.
- `ai_prep_search(parsed)` (Beta, DBR 18.2+) returns chunks under `$.document.contents`, not `$.chunks`. Embed
  `chunk_to_embed` (context-enriched text) and return `chunk_to_retrieve` (raw chunk text) to the model; `chunk_id`
  is the AI Search primary key.
- Plain text or Markdown skips parsing: `read_files(..., format => 'text', wholetext => true)` keeps one row per file.

**Materialize once:** every AI Function call is a billed inference and answers can change between calls. Write each
parse, prep, classify, extract or decide pass to a Delta table once (`CREATE OR REPLACE TABLE ... AS`), set
`delta.enableChangeDataFeed = true` on chunk tables feeding a Delta Sync index, and query the table afterwards
instead of re-running the function inside views or dashboards (`ai_classify` cannot be used in views).

## `claude-code databricks run` (one-shot serverless)

```bash
claude-code databricks run probe.py -p dev
claude-code databricks run train_eval.py --dep "transformers==4.*" --dep peft -p dev --format json
claude-code databricks run check.sql --name nightly-check --no-wait -p qa
```

- Imports the file as a notebook (`/api/2.0/workspace/import`, `SOURCE`) at
  `/Workspace/Users/<userName>/.claude-code/runs/<slug>` (`/Shared/.claude-code/runs/<slug>` when SCIM `Me` is
  unavailable) and prepends `# Databricks notebook source` or `-- Databricks notebook source` when missing.
- Submits `/api/2.2/jobs/runs/submit` with one `main` notebook task on environment `ml_env`, spec
  `{"client": "4", "dependencies": [...]}`; client `"4"` is the environment version that installs `--dep` packages.
- Polls `runs/get` every 2 s until `TERMINATED`, `SKIPPED` or `INTERNAL_ERROR`, then reads `runs/get-output` with
  `.tasks[0].run_id`: get-output rejects the parent run id of a multi-task run.
- Output is the notebook exit value: end the script with `dbutils.notebook.exit(json.dumps(result))`; `print` output
  is not returned. A failed run reports `error` and `error_trace` and exits non-zero.
- `--no-wait` returns `SUBMITTED` with `run_id`; poll later with `bin/databricks jobs get-run <run-id> -p dev`.

## Databricks Sandbox

For an interactive, long-lived shell instead of a one-shot job, a Databricks Sandbox keeps up to 100 GB of
network-attached storage in `/home/sandbox-agent` across stop and start until the sandbox is deleted; about 10 GB of
temporary storage outside the home directory is cleared on stop. `ComputeSpec.inactivity_timeout` auto-stops an idle
sandbox (0 or unset disables auto-stop). Keep checkpoints and caches under `/home/sandbox-agent` or a UC Volume, and
set an inactivity timeout so an idle sandbox stops billing.
