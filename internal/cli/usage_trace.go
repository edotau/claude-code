package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// usageTraceRowCap bounds how many ledger rows one --by report sums.
const usageTraceRowCap = 1_000_000

// runUsageBy sums the filtered rows above the dispatch, by the trace ids on the dispatch records.
func runUsageBy(ctx context.Context, store *ledger.Store, f ledger.Filter, a usageReportArgs,
	refresh *usage.Refresh, streams IO) int {
	dim := usage.GroupDimension(a.by)
	switch dim {
	case usage.GroupByRun, usage.GroupByOrder, usage.GroupByStage, usage.GroupByDispatch:
	default:
		fmt.Fprintf(streams.Err, "claude-code usage: invalid --by %q (want run, order, stage or dispatch)\n", a.by)
		return ExitUsage
	}
	limit, err := parseUsageLimit(a.limit, dim)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code usage: %v\n", err)
		return ExitUsage
	}
	rows, err := store.Recent(ctx, f, usageTraceRowCap)
	if err != nil {
		return failRuntime(streams, "usage", err)
	}
	if len(rows) >= usageTraceRowCap { // totals over a cut window are understated, so say it was cut
		fmt.Fprintf(streams.Err, "claude-code usage: only the newest %d rows were read; narrow the window for full totals\n", usageTraceRowCap)
	}
	groups := usage.RollupByTrace(rows, dim, dispatchTraces(), limit)
	zone := usage.ZoneName(f.Zone, time.Now())
	if a.format == "json" {
		data, err := usage.FormatTraceJSON(usage.TraceReport{Schema: usage.TraceReportSchemaVersion, By: dim,
			Zone: zone, Groups: groups, Refresh: refresh})
		if err != nil {
			return failRuntime(streams, "usage", err)
		}
		_, _ = streams.Out.Write(data)
		return ExitOK
	}
	writeRefreshNote(streams.Out, refresh)
	writeLine(streams.Out, usage.FormatGroupTable(groups, a.by, 80, ansi.ThemeFor(streams.Out)))
	writeReached(streams.Out, groups)
	return ExitOK
}

// dispatchTraces looks a dispatch's trace up in the records under state/dispatch.
func dispatchTraces() usage.TraceLookup {
	byID := map[ids.DispatchID]subagents.Trace{}
	for _, rec := range tree.NewReader(dispatchDir()).Read().Records {
		if rec.Dispatch != nil {
			byID[rec.Dispatch.ID] = rec.Dispatch.Trace
		}
	}
	return func(id ids.DispatchID) (subagents.Trace, bool) {
		t, ok := byID[id]
		return t, ok
	}
}

// parseUsageLimit reads "tokens=N", "output=N" or "spend=USD" into a report-only limit over dim; empty means none.
func parseUsageLimit(raw string, dim usage.GroupDimension) (*meter.Limit, error) {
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
	return &meter.Limit{Name: "usage --limit", Budget: budget, Scope: usage.ScopeOf(dim), Ceiling: int64(n),
		Action: meter.ActionReport}, nil
}

// writeReached lists the groups at or past a limit; it only reports.
func writeReached(w io.Writer, groups []usage.GroupRow) {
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

// writeRefreshNote says when a report refreshed the import first, and when it could not finish.
func writeRefreshNote(w io.Writer, r *usage.Refresh) {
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
		fmt.Fprintf(w, "import refresh stopped at %s; run 'claude-code usage sync' to finish\n", usage.RefreshBudget)
	case r.Error != "":
		fmt.Fprintf(w, "import refresh failed: %s\n", r.Error)
	}
}
