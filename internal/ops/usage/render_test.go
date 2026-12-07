package usage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
)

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
