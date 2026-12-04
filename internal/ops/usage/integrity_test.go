package usage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/usageimport"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
)

type stubNormalizer struct {
	path string
	rows []meter.UsageRow
}

func (s stubNormalizer) Name() string                               { return "stub" }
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

func TestNilStoreRejectionAndRenderers(t *testing.T) {
	if _, err := Sync(context.Background(), nil, nil, nil); err == nil {
		t.Fatal("Sync(nil) succeeded, want error")
	}
	if _, err := Report(context.Background(), nil, ledger.Filter{}); err == nil {
		t.Fatal("Report(nil) succeeded, want error")
	}

	rep := CostReport{BilledMicros: 1_500_000, ShadowMicros: 500_000, Usage: meter.Usage{InputTokens: 2500}}
	raw, err := FormatReportJSON(rep)
	if err != nil {
		t.Fatalf("FormatReportJSON: %v", err)
	}
	var decoded CostReport
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Schema != ReportSchemaVersion || decoded.Rollups == nil {
		t.Fatalf("decoded report = (%+v, %v)", decoded, err)
	}

	plain := ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()}
	if tbl := FormatReportTableWithTheme(rep, plain, 80); !strings.Contains(tbl, "TOTAL") || !strings.Contains(tbl, "$1.50") {
		t.Fatalf("FormatReportTableWithTheme = %q", tbl)
	}
	syncRaw, err := FormatSyncJSON(SyncSummary{RowsImported: 3})
	if err != nil || !strings.Contains(string(syncRaw), `"schema": 1`) {
		t.Fatalf("FormatSyncJSON = (%q, %v)", string(syncRaw), err)
	}
	if tbl := FormatSyncTable(SyncSummary{RowsImported: 3}, plain); !strings.Contains(tbl, "rows_imported") {
		t.Fatalf("FormatSyncTable = %q", tbl)
	}
}
