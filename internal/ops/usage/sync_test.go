package usage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/usageimport"
	"github.com/edotau/claude-code/internal/store/ledger"
)

type stubNormalizer struct {
	path string
	rows []meter.UsageRow
}

func (s stubNormalizer) Name() string { return "stub" }

func (s stubNormalizer) Discover(context.Context) ([]string, error) { return []string{s.path}, nil }

func (s stubNormalizer) ParseFile(_ context.Context, path string, _ int64) (usageimport.ParseResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return usageimport.ParseResult{}, err
	}
	return usageimport.ParseResult{Rows: s.rows, NextOffset: info.Size(), MtimeNS: info.ModTime().UnixNano()}, nil
}

func TestSyncAndReportRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := ledger.Open(ctx, ":memory:", "")
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	src := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(src, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	norm := stubNormalizer{path: src, rows: []meter.UsageRow{
		{
			Schema: ledger.SchemaVersion, ID: "stub:1", Timestamp: ts, Source: meter.SourceTranscript,
			Agent: "claude", Provider: "databricks", Profile: "work", Model: "model-a", Billing: meter.BillingAPI,
			Usage: meter.Usage{InputTokens: 1000, OutputTokens: 500, Requests: 1},
			Spend: meter.Spend{USDMicros: 2_500_000, Billing: meter.BillingAPI},
		},
		{
			Schema: ledger.SchemaVersion, ID: "stub:2", Timestamp: ts, Source: meter.SourceTranscript,
			Agent: "claude", Provider: "claude", Profile: "pro", Model: "model-b", Billing: meter.BillingSubscription,
			Usage: meter.Usage{InputTokens: 2000, Requests: 1},
			Spend: meter.Spend{USDMicros: 1_000_000, Billing: meter.BillingSubscription},
		},
	}}

	sum1, err := Sync(ctx, store, nil, []usageimport.Normalizer{norm})
	if err != nil || sum1.RowsImported != 2 || sum1.FilesUpdated != 1 {
		t.Fatalf("first Sync = (%+v, %v)", sum1, err)
	}
	sum2, err := Sync(ctx, store, nil, []usageimport.Normalizer{norm})
	if err != nil || sum2.RowsImported != 0 || sum2.FilesUpdated != 0 {
		t.Fatalf("incremental Sync = (%+v, %v), want 0 new rows", sum2, err)
	}

	rep, err := Report(ctx, store, ledger.Filter{})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if rep.Schema != ReportSchemaVersion || rep.BilledMicros != 2_500_000 || rep.ShadowMicros != 1_000_000 {
		t.Fatalf("Report totals = billed:%d shadow:%d schema:%d", rep.BilledMicros, rep.ShadowMicros, rep.Schema)
	}
	if len(rep.ByModel) != 2 || rep.ByModel[0].Key != "model-a" {
		t.Fatalf("Report ByModel = %+v", rep.ByModel)
	}
}
