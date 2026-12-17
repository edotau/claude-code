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
The full frozen matrix follows the setup review and is reported separately.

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

## Remaining live evidence

Collect the full frozen model matrix with the reviewed binary. The initial smoke established actual dispatch,
usage reporting, one-repair behavior and invalid-patch accounting. A successful candidate is still needed to
exercise live generation through behavioral grading. Neither deterministic fixtures nor historical fixes establish
model-quality measurements.
