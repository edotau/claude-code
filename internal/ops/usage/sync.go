// Package usage implements incremental transcript synchronization and cost reporting over the ledger.
package usage

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/observe/usageimport"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// SyncSchemaVersion is the JSON schema version of SyncSummary.
const SyncSchemaVersion = 1

// SyncSummary reports the files and rows processed by an incremental usage sync run.
type SyncSummary struct {
	Schema        int `json:"schema"`
	LedgerIndexed int `json:"ledger_indexed"`
	FilesScanned  int `json:"files_scanned"`
	FilesUpdated  int `json:"files_updated"`
	RowsImported  int `json:"rows_imported"`
	RowsPriced    int `json:"rows_priced"`
	Skipped       int `json:"skipped"`
}

// Sync incrementally imports transcripts, enriches missing spend, and upserts rows into ledgerStore.
func Sync(
	ctx context.Context,
	ledgerStore *ledger.Store,
	priceTable *price.Table,
	normalizers []usageimport.Normalizer,
) (SyncSummary, error) {
	if ledgerStore == nil {
		return SyncSummary{}, errors.New("usage: nil ledger store")
	}
	if priceTable == nil {
		priceTable = price.DefaultTable()
	}
	if normalizers == nil {
		normalizers = usageimport.DefaultNormalizers()
	}
	indexed, err := ledgerStore.Follow(ctx)
	if err != nil {
		return SyncSummary{}, err
	}
	_, _ = ledgerStore.PruneProxiedTranscripts(ctx)
	rowsPriced := 0
	stats, err := usageimport.SyncAll(
		ctx,
		normalizers,
		func(path string) usageimport.Cursor {
			return loadImportCursor(ctx, ledgerStore, path)
		},
		func(rows []meter.UsageRow, cur usageimport.Cursor) error {
			priced, saveErr := enrichAndSave(ctx, ledgerStore, priceTable, rows, cur)
			rowsPriced += priced
			return saveErr
		},
	)
	summary := SyncSummary{
		Schema:        SyncSchemaVersion,
		LedgerIndexed: indexed,
		FilesScanned:  stats.FilesScanned,
		FilesUpdated:  stats.FilesUpdated,
		RowsImported:  stats.RowsImported,
		RowsPriced:    rowsPriced,
		Skipped:       stats.Skipped,
	}
	if err == nil { // a run that finished is what RefreshIfStale measures age from
		err = ledgerStore.SetCursor(ctx, ledger.Cursor{Source: SyncCursorSource, UpdatedAt: time.Now().UTC()})
	}
	return summary, err
}

func loadImportCursor(ctx context.Context, store *ledger.Store, path string) usageimport.Cursor {
	key := importCursorKey(path)
	cur, ok, err := store.GetCursor(ctx, key)
	if err != nil || !ok {
		return usageimport.Cursor{Path: path}
	}
	return usageimport.Cursor{
		Path:    cur.Path,
		Offset:  cur.Offset,
		MtimeNS: cur.MtimeNS,
	}
}

func enrichAndSave(
	ctx context.Context,
	store *ledger.Store,
	priceTable *price.Table,
	rows []meter.UsageRow,
	cur usageimport.Cursor,
) (int, error) {
	enriched := make([]meter.UsageRow, len(rows))
	priced := 0
	for i, row := range rows {
		var didPrice bool
		enriched[i], didPrice = enrichRowSpend(row, priceTable)
		if didPrice {
			priced++
		}
	}
	if len(enriched) > 0 {
		if _, err := store.UpsertRows(ctx, enriched); err != nil {
			return priced, err
		}
	}
	err := store.SetCursor(ctx, ledger.Cursor{
		Source:    importCursorKey(cur.Path),
		Path:      cur.Path,
		Offset:    cur.Offset,
		MtimeNS:   cur.MtimeNS,
		UpdatedAt: time.Now().UTC(),
	})
	return priced, err
}

func enrichRowSpend(row meter.UsageRow, priceTable *price.Table) (meter.UsageRow, bool) {
	billing := resolveRowBilling(row)
	row.Billing = billing
	row.Spend.Billing = billing
	if billing == meter.BillingSubscription && row.Spend.USDMicros > 0 {
		if row.Spend.ShadowMicros == 0 {
			row.Spend.ShadowMicros = row.Spend.USDMicros
		}
		row.Spend.USDMicros = 0
	}
	if billing == meter.BillingFree {
		row.Spend.USDMicros = 0
		return row, false
	}
	if row.Spend.USDMicros != 0 || row.Spend.ShadowMicros != 0 || row.Usage.IsZero() {
		return row, false
	}
	ts := row.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	computed := priceTable.ComputeSpend(row.Provider, row.Model, billing, row.Usage, ts)
	if billing == meter.BillingSubscription {
		computed.USDMicros = 0
	}
	row.Spend = computed
	priced := computed.USDMicros > 0 || computed.ShadowMicros > 0 || computed.PriceRef != ""
	return row, priced
}

func resolveRowBilling(row meter.UsageRow) meter.Billing {
	if row.Billing.Valid() && row.Billing != meter.BillingUnknown {
		return row.Billing
	}
	if row.Spend.Billing.Valid() && row.Spend.Billing != meter.BillingUnknown {
		return row.Spend.Billing
	}
	if row.Spend.USDMicros > 0 && row.Spend.ShadowMicros == 0 {
		return meter.BillingAPI
	}
	prov := strings.ToLower(strings.TrimSpace(row.Provider))
	switch prov {
	case "databricks", "ai-gateway":
		return meter.BillingAPI
	case "magnitude":
		return meter.BillingFree
	case "github", "claude", "codex", "copilot", "gemini":
		return meter.BillingSubscription
	}
	if row.Source == meter.SourceTranscript {
		return meter.BillingSubscription
	}
	return meter.BillingAPI
}

func importCursorKey(path string) string {
	return "import:" + filepath.Clean(path)
}
