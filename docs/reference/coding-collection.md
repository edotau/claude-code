---
scope: harness
---

# Coding collection validation (2026-12-16)

Protocol: `coding-live-v1`. The collector extends the historical `script`, `cursor`, and `index` regression probes
with resumable, bounded Databricks patch collection through Pi and OpenCode Serve. See the
[protocol and CLI](benchmark.md#coding-accuracy-live-collection).

An initial live smoke collected one script case on `gpt-5-4-mini` through Pi and OpenCode Serve, with one repair
allowed on each runner. All four responses completed through canonical dispatch with reported usage. All four
patches were malformed or did not match the supplied source, so no candidate reached behavioral grading.
The sample verifies collection and failure accounting; it does not establish general model coding accuracy.
The full frozen matrix completed on 2026-12-17 with collector exit code 0; its results follow below.

## Observed controls

| Case | Broken historical control | Fixed historical control |
| --- | --- | --- |
| `script` | Failed interpreter refresh and shim delegation | Passed |
| `cursor` | Failed replay ordering and concurrent exactly-once delivery | Passed |
| `index` | Failed size bounds and impossible-tail preservation | Passed |

The index probe additionally rejects a renderer that returns only a header and a writer that always returns an
error. A historical script fix passed through strict patch validation, application, deterministic candidate commit,
and behavioral grading. Frozen prompts contain neither solution commits nor probe source.

## Verification

- `go build ./...` and `go vet ./...`.
- `claude-code graph check --tests --format json` reported zero unwaived layer violations.
- `go test -race ./internal/dispatch/eval ./internal/cli`.
- `go test -tags=regression ./internal/dispatch/eval -run '^TestCoding(IndexProbe|FrozenPrompts|HistoricalPatch)' -count=1`.
- `go run ./cmd/claude-code workflow eval coding --format json`: all six expected broken/fixed controls matched.
- Collector help and invalid-argument paths; no live inference was needed for these checks.

Unit coverage includes patch escapes and unsupported edits, symlinks, apply failures, candidate commits, model
selection/deduplication, sanitized provenance, substituted models, hidden retries, unknown usage, separate grading
and transport denominators, one repair only, bounded concurrency, timeouts, exclusive output locking, manifest
compatibility, and resuming received/interrupted attempts without duplicate inference.

## Completed frozen matrix

The matrix contains 48 models × Pi/OpenCode Serve × three cases: 288 unique terminal cells and 475 attempts,
including 187 repairs. All six historical controls matched. Cell files matched the final report, prompt hashes
matched the frozen manifest, dispatch IDs were unique, and observed dispatch overlap never exceeded two.

| Attempt outcome | First attempts | Repairs | Total |
| --- | ---: | ---: | ---: |
| Passed behavioral grading | 6 | 3 | 9 |
| Reached behavioral/build grading | 12 | 17 | 29 |
| Attempts | 288 | 187 | 475 |

Across all attempts, 20 failed code grading, 348 were invalid patches, and 98 had transport errors. Final cell
outcomes were 9 passed, 14 wrong code, 167 invalid patch and 98 transport error. Seven successful cells solved the
script case and two solved cursor; none solved index. Raw collector `graded` denominators include invalid patches;
only 29 attempts reached candidate grading. The derived summaries distinguish those counts.

All 475 attempts recorded provider `databricks` and surface `serving`, with no route/runner substitution or protocol
mismatch. Upstream `reported_model` was absent throughout, so backend identity is not independently confirmed beyond
recorded route provenance. No tools were observed. Reported usage was 5,799,745 tokens over 377 attempts; usage for
98 attempts is unknown, making the complete token total unknown. The wall span was approximately 107 minutes.

The strict unified-diff contract dominates this result. There were 199 malformed-hunk attempts. In an earlier
partial diagnostic sample, 20 of 33 malformed patches applied with `git apply --recount`; this was neither a full
matrix regrade nor evidence that the resulting code passed. All 98 transport reasons were `timeout_or_cancelled`
under the frozen 60-second limit; no operator cancellation occurred. These three cases do not support general
model-accuracy rankings or a 100× improvement claim.

Local artifacts are under `state/evals/coding/matrix-492SmNXl/`: `manifest.json`, `report.json`, 288 cell records,
`analysis-summary.json`, and `analysis-summary.md`. The original executable and raw artifacts remain unchanged.

- Collector revision: `38aa4f4715b92501a07ddda167c950d5f93a4c63`.
- Collector SHA256: `2a32818e3610e9af6edd2c1ce90a290882938f5b39ac2ff605883635959357b3`.
- Manifest SHA256: `1941aa35656c724c44745b3cd2bbfbd91b9e109e4d97e7cf36377880eb51af04`.
- Report SHA256: `3031a1a505bf4d625d02726dd7d83ccf6434c59b3c3d5e89b52ffefa2aadbb5b`.
