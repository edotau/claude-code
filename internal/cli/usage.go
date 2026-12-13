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
	"github.com/edotau/claude-code/internal/core/route"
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
		Synopsis:   []string{"[flags]", "sync [flags]", "credit [flags]"},
		ValueFlags: usageValueFlags,
		Commands: []verb.Command{
			{Name: "sync", Group: "LEDGER", Summary: "index the ledger log and import agent session usage", Run: runUsageSync},
			{Name: "credit", Group: "LEDGER", Summary: "show, set or remove a login's prepaid credit grant", Run: runUsageCredit},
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
	report.Quotas = gateway.AgyUsageQuotas(ctx)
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
	theme := ansi.ThemeFor(streams.Out)
	if len(report.Rollups) == 0 {
		if q := usage.FormatQuotaSummary(report.Quotas, theme); q != "" {
			verb.WriteLine(streams.Out, q)
		}
		fmt.Fprintln(streams.Out, "no usage recorded (run 'claude-code usage sync')")
		return verb.ExitOK
	}
	if a.cost {
		verb.WriteLine(streams.Out, usage.FormatReportTableWithTheme(report, theme, 80))
		return verb.ExitOK
	}
	if q := usage.FormatQuotaSummary(report.Quotas, theme); q != "" {
		verb.WriteLine(streams.Out, q)
	}
	verb.WriteLine(streams.Out, usage.FormatGroupTable(report.ByAgent, "agent", 80, theme))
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

const usageCreditUsage = "claude-code usage credit [--set <usd> | --rm] [--provider P --profile P] [--expires YYYY-MM-DD] " +
	"[--format text|json]"

type usageCreditArgs struct {
	set, provider, profile, expires, format string
	rm                                      bool
}

// runUsageCredit shows each grant and what is left of it; --set and --rm change one login's grant in the vault.
func runUsageCredit(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("usage credit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a usageCreditArgs
	fs.StringVar(&a.set, "set", "", "grant this many US dollars from now")
	fs.BoolVar(&a.rm, "rm", false, "remove the login's grant")
	fs.StringVar(&a.provider, "provider", "", "provider of the login")
	fs.StringVar(&a.profile, "profile", "", "profile of the login")
	fs.StringVar(&a.expires, "expires", "", "last day of the grant (YYYY-MM-DD, local time)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(usageCreditUsage))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "usage credit", pos, a.format); code != -1 {
		return code
	}
	if a.set != "" || a.rm || a.expires != "" {
		if err := changeUsageCredit(ctx, a, time.Now()); err != nil {
			return verb.FailRuntime(streams, "usage credit", err)
		}
	}
	return showUsageCredit(ctx, a, streams)
}

// changeUsageCredit writes one login's grant to the vault's credit overlay, or removes it.
func changeUsageCredit(ctx context.Context, a usageCreditArgs, now time.Time) error {
	login := route.ProviderID(a.provider).Login(route.ProfileID(a.profile))
	if a.provider == "" || a.profile == "" || !login.Valid() || (a.set != "" && a.rm) {
		return fmt.Errorf("--set or --rm needs --provider and --profile, and only one of the two")
	}
	grant := meter.Credit{Login: string(login), SetAt: now}
	var err error
	if !a.rm || a.expires != "" {
		if grant, err = usageCreditGrant(a, grant, now); err != nil {
			return err
		}
	}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	book, err := usage.LoadCredits(store)
	if err != nil {
		return err
	}
	if a.rm {
		return usage.SaveCredits(store, book.Without(string(login)))
	}
	return usage.SaveCredits(store, book.With(grant))
}

// usageCreditGrant fills the grant's amount and expiry from the flags, before any vault is opened.
func usageCreditGrant(a usageCreditArgs, grant meter.Credit, now time.Time) (meter.Credit, error) {
	if a.set == "" {
		return grant, fmt.Errorf("--expires needs --set")
	}
	var err error
	if grant.Granted, err = usage.ParseUSD(a.set); err != nil {
		return grant, err
	}
	if a.expires == "" {
		return grant, nil
	}
	day, err := time.ParseInLocation("2006-01-02", a.expires, time.Local)
	if err != nil {
		return grant, fmt.Errorf("--expires: %w", err)
	}
	grant.Expires = day.AddDate(0, 0, 1) // the named day is the last one the grant covers
	if !grant.Expires.After(now) {
		return grant, fmt.Errorf("--expires %s is already past; the grant would be expired", a.expires)
	}
	return grant, nil
}

func showUsageCredit(ctx context.Context, a usageCreditArgs, streams verb.IO) int {
	vaultStore, err := gateway.OpenVaultReadOnly(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "usage credit", err)
	}
	book, err := usage.LoadCredits(vaultStore)
	_ = vaultStore.Close()
	if err != nil {
		return verb.FailRuntime(streams, "usage credit", err)
	}
	store, err := gateway.OpenUsageLedger(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "usage credit", err)
	}
	defer func() { _ = store.Close() }()
	rows, err := usage.CreditReport(ctx, usage.CreditSource{Ledger: store, Book: book}, time.Now())
	if err != nil {
		return verb.FailRuntime(streams, "usage credit", err)
	}
	if a.format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	verb.WriteLine(streams.Out, usage.FormatCredits(rows))
	return verb.ExitOK
}
