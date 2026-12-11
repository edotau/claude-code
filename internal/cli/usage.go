package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
	"github.com/edotau/claude-code/internal/verb"
)

// NewUsageVerb returns the top-level "usage" verb for token and cost reports over the usage ledger.
func NewUsageVerb() verb.Verb {
	return verb.Verb{
		Name:    "usage",
		Summary: "token and cost reports from the usage ledger; sync imports",
		Run:     runUsage,
	}
}

var usageValueFlags = []string{"since", "agent", "provider", "format", "by", "limit"}

func runUsage(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, usageSpec())
}

func usageSpec() verb.Spec {
	return verb.Spec{
		Name:       "usage",
		Synopsis:   []string{"[flags]", "sync [flags]"},
		ValueFlags: usageValueFlags,
		Commands: []verb.Command{
			{Name: "sync", Group: "LEDGER", Summary: "index the ledger log and import agent session usage", Run: runUsageSync},
		},
		Notes:    []string{"Bare, reports tokens by agent; --cost shows the per-day cost table."},
		Fallback: runUsageReport,
		Bare:     true,
	}
}

type usageReportArgs struct {
	since, agent, provider, format string
	by, limit                      string
	cost, noRefresh                bool
}

func runUsageReport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a usageReportArgs
	fs.StringVar(&a.since, "since", "7d", "window start: Nd (days back) or YYYY-MM-DD")
	fs.BoolVar(&a.cost, "cost", false, "show the per-day billed/shadow cost table")
	fs.StringVar(&a.agent, "agent", "", "filter by agent")
	fs.StringVar(&a.provider, "provider", "", "filter by provider")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.by, "by", "", "sum by: day, agent, provider, profile, model, run, order, stage, dispatch or runner")
	fs.StringVar(&a.limit, "limit", "", "with --by, report groups against tokens=N, output=N or spend=USD (report only)")
	fs.BoolVar(&a.noRefresh, "no-refresh", false, "do not import new agent sessions before reporting")
	pos, code := verb.ParseFlags(fs, args, streams, usageSpec().WithFlags(fs).Help)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "usage", pos, a.format); code != -1 {
		return code
	}
	since, err := usage.ParseSince(a.since, time.Now())
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code usage: %v\n", err)
		return verb.ExitUsage
	}
	store, err := gateway.OpenUsageLedger(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "usage", err)
	}
	defer func() { _ = store.Close() }()
	var refresh *usage.Refresh
	if !a.noRefresh {
		r := usage.RefreshIfStale(ctx, store, gateway.UsagePriceTable(), time.Now())
		refresh = &r
	}
	filter := ledger.Filter{Since: since, Agent: a.agent, Provider: a.provider, Zone: time.Local}
	if a.by != "" {
		return runUsageBy(ctx, store, filter, a, refresh, streams)
	}
	report, err := usage.Report(ctx, store, filter)
	if err != nil {
		return verb.FailRuntime(streams, "usage", err)
	}
	report.Refresh = refresh
	return renderUsageReport(streams, report, a)
}

func renderUsageReport(streams verb.IO, report usage.CostReport, a usageReportArgs) int {
	if a.format == "json" {
		data, err := usage.FormatReportJSON(report)
		if err != nil {
			return verb.FailRuntime(streams, "usage", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	usage.WriteRefreshNote(streams.Out, report.Refresh)
	fmt.Fprintf(streams.Out, "since %s  calls: %d  billed: %s  shadow: %s  days in %s\n",
		report.Since.Local().Format("2006-01-02"), report.Usage.Requests,
		report.BilledMicros.FormatUSD(), report.ShadowMicros.FormatUSD(), report.Zone)
	if len(report.Rollups) == 0 {
		fmt.Fprintln(streams.Out, "no usage recorded (run 'claude-code usage sync')")
		return verb.ExitOK
	}
	if a.cost {
		verb.WriteLine(streams.Out, usage.FormatReportTableWithTheme(report, ansi.ThemeFor(streams.Out), 80))
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, usage.FormatGroupTable(report.ByAgent, "agent", 80, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

func runUsageSync(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("usage sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code usage sync [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "usage sync", pos, *format); code != -1 {
		return code
	}
	store, err := gateway.OpenUsageLedger(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "usage sync", err)
	}
	defer func() { _ = store.Close() }()
	summary, err := usage.Sync(ctx, store, gateway.UsagePriceTable(), nil)
	if err != nil {
		return verb.FailRuntime(streams, "usage sync", err)
	}
	if *format == "json" {
		data, err := usage.FormatSyncJSON(summary)
		if err != nil {
			return verb.FailRuntime(streams, "usage sync", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, usage.FormatSyncTable(summary, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

// runUsageBy sums the filtered rows above the dispatch, by the trace ids on the dispatch records.
func runUsageBy(ctx context.Context, store *ledger.Store, f ledger.Filter, a usageReportArgs,
	refresh *usage.Refresh, streams verb.IO) int {
	dim := usage.GroupDimension(a.by)
	if dim == usage.GroupByRunner {
		return runUsageByRunner(ctx, store, f, a, refresh, streams)
	}
	limit, err := usage.ParseLimit(a.limit, dim)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code usage: %v\n", err)
		return verb.ExitUsage
	}
	switch dim {
	case usage.GroupByDay, usage.GroupByAgent, usage.GroupByProvider, usage.GroupByProfile, usage.GroupByModel:
		return runUsageByReportDim(ctx, store, f, dim, limit, a, refresh, streams)
	case usage.GroupByRun, usage.GroupByOrder, usage.GroupByStage, usage.GroupByDispatch:
	default:
		fmt.Fprintf(streams.Err,
			"claude-code usage: invalid --by %q (want day, agent, provider, profile, model, run, order, stage, dispatch or runner)\n",
			a.by)
		return verb.ExitUsage
	}
	rows, err := store.Recent(ctx, f, usage.TraceRowCap)
	if err != nil {
		return verb.FailRuntime(streams, "usage", err)
	}
	if len(rows) >= usage.TraceRowCap { // totals over a cut window are understated, so say it was cut
		fmt.Fprintf(streams.Err, "claude-code usage: only the newest %d rows were read; narrow the window for full totals\n", usage.TraceRowCap)
	}
	groups := usage.RollupByTrace(rows, dim, dispatchTraces(), limit)
	return writeUsageGroups(f, dim, groups, a, refresh, streams)
}

func runUsageByReportDim(
	ctx context.Context, store *ledger.Store, f ledger.Filter, dim usage.GroupDimension, limit *meter.Limit,
	a usageReportArgs, refresh *usage.Refresh, streams verb.IO,
) int {
	report, err := usage.Report(ctx, store, f)
	if err != nil {
		return verb.FailRuntime(streams, "usage", err)
	}
	groups, _ := report.GroupsFor(dim, limit)
	return writeUsageGroups(f, dim, groups, a, refresh, streams)
}

func writeUsageGroups(
	f ledger.Filter, dim usage.GroupDimension, groups []usage.GroupRow, a usageReportArgs,
	refresh *usage.Refresh, streams verb.IO,
) int {
	zone := usage.ZoneName(f.Zone, time.Now())
	if a.format == "json" {
		data, err := usage.FormatTraceJSON(usage.TraceReport{Schema: usage.TraceReportSchemaVersion, By: dim,
			Zone: zone, Groups: groups, Refresh: refresh})
		if err != nil {
			return verb.FailRuntime(streams, "usage", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	usage.WriteRefreshNote(streams.Out, refresh)
	verb.WriteLine(streams.Out, usage.FormatGroupTable(groups, string(dim), 80, ansi.ThemeFor(streams.Out)))
	usage.WriteReached(streams.Out, groups)
	return verb.ExitOK
}

func runUsageByRunner(ctx context.Context, store *ledger.Store, f ledger.Filter, a usageReportArgs,
	refresh *usage.Refresh, streams verb.IO) int {
	rows, err := store.Recent(ctx, f, usage.TraceRowCap)
	if err != nil {
		return verb.FailRuntime(streams, "usage", err)
	}
	runners := usage.RollupByRunner(dispatchRecords(), rows, f)
	zone := usage.ZoneName(f.Zone, time.Now())
	if a.format == "json" {
		data, err := usage.FormatRunnerJSON(usage.RunnerReport{
			Schema: usage.RunnerReportSchemaVersion, Zone: zone, Runners: runners, Refresh: refresh,
		})
		if err != nil {
			return verb.FailRuntime(streams, "usage", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	usage.WriteRefreshNote(streams.Out, refresh)
	if len(runners) == 0 {
		fmt.Fprintln(streams.Out, "no dispatch records in window")
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, usage.FormatRunnerTable(runners, 80, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

// dispatchRecords loads recorded dispatches from state/dispatch for runner telemetry rollups.
func dispatchRecords() []subagents.Dispatch {
	recs := tree.NewReader(agents.DispatchDir()).Read().Records
	out := make([]subagents.Dispatch, 0, len(recs))
	for _, rec := range recs {
		if rec.Dispatch != nil {
			out = append(out, *rec.Dispatch)
		}
	}
	return out
}

// dispatchTraces looks a dispatch's trace up in the records under state/dispatch.
func dispatchTraces() usage.TraceLookup {
	byID := map[ids.DispatchID]subagents.Trace{}
	for _, rec := range tree.NewReader(agents.DispatchDir()).Read().Records {
		if rec.Dispatch != nil {
			byID[rec.Dispatch.ID] = rec.Dispatch.Trace
		}
	}
	return func(id ids.DispatchID) (subagents.Trace, bool) {
		t, ok := byID[id]
		return t, ok
	}
}
