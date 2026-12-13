package usage

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
		if ru.Usage.TotalTokens() == 0 && billed == 0 && shadow == 0 {
			continue
		}
		rows = append(rows, []string{
			nonEmpty(ru.Key.Day, "-"),
			nonEmpty(ru.Key.Agent, "-"),
			compactMiddle(profileGroupKey(ru.Key), 14),
			nonEmpty(ru.Key.Model, "-"),
			formatCompactTokens(ru.Usage.TotalTokens()),
			formatRollupBilledCell(ru, billed, shadow, theme),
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
	out := tbl.Render()
	if len(report.Quotas) > 0 {
		out = FormatQuotaSummary(report.Quotas, theme) + "\n" + out
	}
	return out
}

// FormatQuotaSummary renders quota rows as one "quotas: ..." line, or "" when there are none.
func FormatQuotaSummary(quotas []QuotaRow, theme ansi.Theme) string {
	if len(quotas) == 0 {
		return ""
	}
	parts := make([]string, 0, len(quotas))
	for _, q := range quotas {
		parts = append(parts, formatQuotaPart(q, theme))
	}
	return "quotas: " + strings.Join(parts, " · ")
}

func formatQuotaPart(q QuotaRow, theme ansi.Theme) string {
	name := q.Provider
	if q.Group != "" {
		name += "·" + q.Group
	}
	used := math.Round(q.UsedPercent*10) / 10
	left := math.Round((100-q.UsedPercent)*10) / 10
	pct := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "%" }
	text := pct(used) + " used (" + pct(left) + " left)"
	switch q.State {
	case "exceeded":
		text = theme.Err(text)
	case "warn":
		text = theme.Warn(text)
	default:
		text = theme.OK(text)
	}
	return name + " " + text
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

func formatRollupBilledCell(ru meter.Rollup, billed, shadow meter.MicroUSD, theme ansi.Theme) string {
	if billed <= 0 && shadow <= 0 && ru.Spend.Estimated && ru.Spend.PriceRef == "" {
		return theme.Dim("unpriced")
	}
	return formatBilledCell(billed, theme)
}

func formatBilledCell(m meter.MicroUSD, theme ansi.Theme) string {
	if m <= 0 {
		return theme.Dim("$0.00")
	}
	return theme.OK(m.FormatUSD())
}

// compactMiddle preserves both ends of long provider·profile keys so workspace suffixes stay readable in 80 cols.
func compactMiddle(s string, maxRunes int) string {
	if maxRunes < 5 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	tail := (maxRunes + 1) / 2
	head := maxRunes - 1 - tail
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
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

// ParseSince accepts "Nd" (N days before now, at local midnight) or an ISO date "YYYY-MM-DD".
func ParseSince(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return time.Time{}, fmt.Errorf("invalid --since %q (want Nd or YYYY-MM-DD)", raw)
		}
		y, m, d := now.AddDate(0, 0, -n).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location()).UTC(), nil
	}
	t, err := time.ParseInLocation("2006-01-02", raw, now.Location())
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --since %q (want Nd or YYYY-MM-DD)", raw)
	}
	return t.UTC(), nil
}

// TraceRowCap bounds how many ledger rows one --by report sums.
const TraceRowCap = 1_000_000

// ParseLimit reads "tokens=N", "output=N" or "spend=USD" into a report-only limit over dim; empty means none.
func ParseLimit(raw string, dim GroupDimension) (*meter.Limit, error) {
	if raw == "" {
		return nil, nil
	}
	name, val, ok := strings.Cut(raw, "=")
	budget := meter.Budget(name)
	n, err := strconv.ParseFloat(val, 64)
	known := budget == meter.BudgetTokens || budget == meter.BudgetOutput || budget == meter.BudgetSpend
	if budget == meter.BudgetSpend {
		n *= float64(meter.MicrosPerUSD)
	}
	// The ceiling is whole units: a fraction below one, NaN, an infinity or a value past int64 names no limit.
	if !ok || err != nil || !known || !(n >= 1 && n < 1<<62) {
		return nil, fmt.Errorf("invalid --limit %q (want tokens=N, output=N or spend=USD)", raw)
	}
	return &meter.Limit{Name: "usage --limit", Budget: budget, Scope: ScopeOf(dim), Ceiling: int64(n),
		Action: meter.ActionReport}, nil
}

// WriteReached lists the groups at or past a limit; it only reports.
func WriteReached(w io.Writer, groups []GroupRow) {
	for _, g := range groups {
		e := g.Limit
		switch {
		case e == nil:
		case e.Exceeded:
			fmt.Fprintf(w, "reached: %s %s used %d of %d %s (%.0f%%)\n", g.Dimension, g.Key, e.Used,
				e.Limit.Ceiling, e.Limit.Budget.Unit(), e.Pct)
		case e.Warning:
			fmt.Fprintf(w, "near: %s %s used %d of %d %s (%.0f%%)\n", g.Dimension, g.Key, e.Used,
				e.Limit.Ceiling, e.Limit.Budget.Unit(), e.Pct)
		}
	}
}

// WriteRefreshNote says when a report refreshed the import first, and when it could not finish.
func WriteRefreshNote(w io.Writer, r *Refresh) {
	if r == nil || !r.Ran {
		return
	}
	age := "never synced before"
	if !r.LastSync.IsZero() {
		age = "last sync " + time.Since(r.LastSync).Round(time.Minute).String() + " ago"
	}
	fmt.Fprintf(w, "refreshed import (%s): %d rows from %d files\n", age, r.Summary.RowsImported, r.Summary.FilesUpdated)
	switch {
	case r.TimedOut:
		fmt.Fprintf(w, "import refresh stopped at %s; run 'claude-code usage sync' to finish\n", RefreshBudget)
	case r.Error != "":
		fmt.Fprintf(w, "import refresh failed: %s\n", r.Error)
	}
}
