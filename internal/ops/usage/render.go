package usage

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/ansi"
)

// FormatReportTable renders a CostReport as a clean text table via platform/ansi.
func FormatReportTable(report CostReport) string {
	return FormatReportTableWithTheme(report, ansi.DefaultTheme(), 80)
}

// FormatReportTableWithTheme renders a CostReport table using theme and maxWidth.
func FormatReportTableWithTheme(report CostReport, theme ansi.Theme, maxWidth int) string {
	if maxWidth <= 0 {
		maxWidth = 80
	}
	rows := make([][]string, 0, len(report.Rollups)+1)
	for _, ru := range report.Rollups {
		billed, shadow := splitRollupSpend(ru)
		rows = append(rows, []string{
			nonEmpty(ru.Key.Day, "-"),
			nonEmpty(ru.Key.Agent, "-"),
			profileGroupKey(ru.Key),
			nonEmpty(ru.Key.Model, "-"),
			formatCompactTokens(ru.Usage.TotalTokens()),
			formatBilledCell(billed, theme),
			formatShadowCell(shadow, theme),
		})
	}
	rows = append(rows, []string{
		theme.Bold("TOTAL"),
		"-",
		"-",
		"-",
		theme.Bold(formatCompactTokens(report.Usage.TotalTokens())),
		theme.Bold(report.BilledMicros.FormatUSD()),
		theme.Dim(report.ShadowMicros.FormatUSD()),
	})
	tbl := ansi.Table{
		Columns:  []string{"DAY", "AGENT", "PROFILE", "MODEL", "TOKENS", "BILLED", "SHADOW"},
		Rows:     rows,
		MaxWidth: maxWidth,
		Theme:    theme,
	}
	return tbl.Render()
}

// FormatGroupTable renders one grouped dimension slice of CostReport as an ansi.Table.
func FormatGroupTable(rows []GroupRow, dimLabel string, maxWidth int, theme ansi.Theme) string {
	if maxWidth <= 0 {
		maxWidth = 80
	}
	if dimLabel == "" {
		dimLabel = "GROUP"
	}
	tableRows := make([][]string, 0, len(rows))
	for _, r := range rows {
		tableRows = append(tableRows, []string{
			nonEmpty(r.Key, "unknown"),
			strconv.FormatInt(r.Usage.Requests, 10),
			formatCompactTokens(r.Usage.TotalTokens()),
			r.BilledMicros.FormatUSD(),
			r.ShadowMicros.FormatUSD(),
		})
		for _, t := range r.Tries {
			tableRows = append(tableRows, []string{"  try " + strconv.Itoa(t.Try), strconv.FormatInt(t.Usage.Requests, 10),
				formatCompactTokens(t.Usage.TotalTokens()), t.BilledMicros.FormatUSD(), t.ShadowMicros.FormatUSD()})
		}
	}
	tbl := ansi.Table{
		Columns:  []string{strings.ToUpper(dimLabel), "CALLS", "TOKENS", "BILLED", "SHADOW"},
		Rows:     tableRows,
		MaxWidth: maxWidth,
		Theme:    theme,
	}
	return tbl.Render()
}

// FormatReportJSON encodes report as a versioned JSON document (schema: 1).
func FormatReportJSON(report CostReport) ([]byte, error) {
	if report.Schema == 0 {
		report.Schema = ReportSchemaVersion
	}
	if report.Rollups == nil {
		report.Rollups = []meter.Rollup{}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("usage: marshal cost report: %w", err)
	}
	return append(data, '\n'), nil
}

// RenderTable renders the CostReport as a text table via platform/ansi.
func (r CostReport) RenderTable() string {
	return FormatReportTable(r)
}

// RenderJSON encodes the CostReport as JSON (schema: 1).
func (r CostReport) RenderJSON() ([]byte, error) {
	return FormatReportJSON(r)
}

// FormatSyncTable renders a SyncSummary as a compact text table via platform/ansi.
func FormatSyncTable(summary SyncSummary, theme ansi.Theme) string {
	tbl := ansi.Table{
		Theme:   theme,
		Columns: []string{"METRIC", "COUNT"},
		Rows: [][]string{
			{"ledger_indexed", strconv.Itoa(summary.LedgerIndexed)},
			{"files_scanned", strconv.Itoa(summary.FilesScanned)},
			{"files_updated", strconv.Itoa(summary.FilesUpdated)},
			{"rows_imported", strconv.Itoa(summary.RowsImported)},
			{"rows_priced", strconv.Itoa(summary.RowsPriced)},
			{"skipped", strconv.Itoa(summary.Skipped)},
		},
		MaxWidth: 80,
	}
	return tbl.Render()
}

// FormatSyncJSON encodes a SyncSummary as a versioned JSON document (schema: 1).
func FormatSyncJSON(summary SyncSummary) ([]byte, error) {
	if summary.Schema == 0 {
		summary.Schema = SyncSchemaVersion
	}
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("usage: marshal sync summary: %w", err)
	}
	return append(data, '\n'), nil
}

func formatBilledCell(m meter.MicroUSD, theme ansi.Theme) string {
	if m <= 0 {
		return theme.Dim("$0.00")
	}
	return theme.OK(m.FormatUSD())
}

func formatShadowCell(m meter.MicroUSD, theme ansi.Theme) string {
	if m <= 0 {
		return theme.Dim("$0.00")
	}
	return theme.Dim(m.FormatUSD())
}

func formatCompactTokens(tokens int64) string {
	switch {
	case tokens >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", float64(tokens)/1_000_000_000)
	case tokens >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
	case tokens >= 1_000:
		return fmt.Sprintf("%.1fK", float64(tokens)/1_000)
	default:
		return strconv.FormatInt(tokens, 10)
	}
}

func nonEmpty(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

// FormatTraceJSON encodes a TraceReport as a versioned JSON document (schema: 1).
func FormatTraceJSON(report TraceReport) ([]byte, error) {
	if report.Groups == nil {
		report.Groups = []GroupRow{}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("usage: marshal trace report: %w", err)
	}
	return append(data, '\n'), nil
}
