package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// NewUsageVerb returns the top-level "usage" verb for token and cost reports over the usage ledger.
func NewUsageVerb() Verb {
	return Verb{
		Name:    "usage",
		Summary: "token and cost reports from the usage ledger; sync imports",
		Run:     runUsage,
	}
}

var usageValueFlags = []string{"since", "agent", "provider", "format", "by", "limit"}

func runUsage(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, usageSpec())
}

func usageSpec() subVerbSpec {
	return subVerbSpec{
		name:       "usage",
		synopsis:   []string{"[flags]", "sync [flags]"},
		valueFlags: usageValueFlags,
		commands: []command{
			{name: "sync", group: "LEDGER", summary: "index the ledger log and import agent session usage", run: runUsageSync},
		},
		notes:    []string{"Bare, reports tokens by agent; --cost shows the per-day cost table."},
		fallback: runUsageReport,
		bare:     true,
	}
}

// openUsageLedger opens (or creates) the usage ledger under <StateDir>/usage/.
func openUsageLedger(ctx context.Context) (*ledger.Store, error) {
	dir := filepath.Join(paths.StateDir(), "usage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create usage directory %q: %w", dir, err)
	}
	return ledger.Open(ctx, filepath.Join(dir, "ledger.db"), filepath.Join(dir, "ledger.jsonl"))
}

type usageReportArgs struct {
	since, agent, provider, format string
	by, limit                      string
	cost, noRefresh                bool
}

func runUsageReport(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a usageReportArgs
	fs.StringVar(&a.since, "since", "7d", "window start: Nd (days back) or YYYY-MM-DD")
	fs.BoolVar(&a.cost, "cost", false, "show the per-day billed/shadow cost table")
	fs.StringVar(&a.agent, "agent", "", "filter by agent")
	fs.StringVar(&a.provider, "provider", "", "filter by provider")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.by, "by", "", "sum above the dispatch: run, order, stage or dispatch")
	fs.StringVar(&a.limit, "limit", "", "with --by, report groups against tokens=N, output=N or spend=USD (report only)")
	fs.BoolVar(&a.noRefresh, "no-refresh", false, "do not import new agent sessions before reporting")
	pos, code := parseFlags(fs, args, streams, usageSpec().withFlags(fs).help)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "usage", pos, a.format); code != -1 {
		return code
	}
	since, err := parseUsageSince(a.since, time.Now())
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code usage: %v\n", err)
		return ExitUsage
	}
	store, err := openUsageLedger(ctx)
	if err != nil {
		return failRuntime(streams, "usage", err)
	}
	defer func() { _ = store.Close() }()
	var refresh *usage.Refresh
	if !a.noRefresh {
		r := usage.RefreshIfStale(ctx, store, usagePriceTable(), time.Now())
		refresh = &r
	}
	filter := ledger.Filter{Since: since, Agent: a.agent, Provider: a.provider, Zone: time.Local}
	if a.by != "" {
		return runUsageBy(ctx, store, filter, a, refresh, streams)
	}
	report, err := usage.Report(ctx, store, filter)
	if err != nil {
		return failRuntime(streams, "usage", err)
	}
	report.Refresh = refresh
	return renderUsageReport(streams, report, a)
}

func renderUsageReport(streams IO, report usage.CostReport, a usageReportArgs) int {
	if a.format == "json" {
		data, err := usage.FormatReportJSON(report)
		if err != nil {
			return failRuntime(streams, "usage", err)
		}
		_, _ = streams.Out.Write(data)
		return ExitOK
	}
	writeRefreshNote(streams.Out, report.Refresh)
	fmt.Fprintf(streams.Out, "since %s  calls: %d  billed: %s  shadow: %s  days in %s\n",
		report.Since.Local().Format("2006-01-02"), report.Usage.Requests,
		report.BilledMicros.FormatUSD(), report.ShadowMicros.FormatUSD(), report.Zone)
	if len(report.Rollups) == 0 {
		fmt.Fprintln(streams.Out, "no usage recorded (run 'claude-code usage sync')")
		return ExitOK
	}
	if a.cost {
		writeLine(streams.Out, usage.FormatReportTableWithTheme(report, ansi.ThemeFor(streams.Out), 80))
		return ExitOK
	}
	writeLine(streams.Out, usage.FormatGroupTable(report.ByAgent, "agent", 80, ansi.ThemeFor(streams.Out)))
	return ExitOK
}

// parseUsageSince accepts "Nd" (N days before now, at local midnight) or an ISO date "YYYY-MM-DD".
func parseUsageSince(raw string, now time.Time) (time.Time, error) {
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

func runUsageSync(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("usage sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code usage sync [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "usage sync", pos, *format); code != -1 {
		return code
	}
	store, err := openUsageLedger(ctx)
	if err != nil {
		return failRuntime(streams, "usage sync", err)
	}
	defer func() { _ = store.Close() }()
	summary, err := usage.Sync(ctx, store, usagePriceTable(), nil)
	if err != nil {
		return failRuntime(streams, "usage sync", err)
	}
	if *format == "json" {
		data, err := usage.FormatSyncJSON(summary)
		if err != nil {
			return failRuntime(streams, "usage sync", err)
		}
		_, _ = streams.Out.Write(data)
		return ExitOK
	}
	writeLine(streams.Out, usage.FormatSyncTable(summary, ansi.ThemeFor(streams.Out)))
	return ExitOK
}

// profileBilling reads a login's billing from the registry's profile row, which inherits its provider's default.
func profileBilling(reg *registry.Registry) func(route.LoginID) meter.Billing {
	return func(l route.LoginID) meter.Billing {
		if _, prof, ok := reg.Profile(l.Provider(), l.Profile()); ok && prof.Billing.Valid() {
			return prof.Billing
		}
		return meter.BillingUnknown
	}
}

// usageSettler stamps the embedded list price on each proxy row before it reaches the ledger.
func usageSettler(sink price.Sink) price.Settler {
	return price.Settler{Next: sink, Table: usagePriceTable()}
}

// usagePriceTable is the embedded list-price table, or the built-in one when the embedded file does not load.
func usagePriceTable() *price.Table {
	table, err := price.LoadJSON(assets.PriceDefaults())
	if err != nil {
		return price.DefaultTable()
	}
	return table
}
