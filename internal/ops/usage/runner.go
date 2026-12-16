package usage

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// GroupByRunner aggregates Harbor/terminal_bench-style reliability, cache, latency, and spend metrics per runner.
const GroupByRunner GroupDimension = "runner"

// RunnerReportSchemaVersion is the JSON schema version of RunnerReport.
const RunnerReportSchemaVersion = 1

// RunnerRow holds execution quality, cache efficiency, latency percentiles, and spend for one runner (cli/serve/pi).
type RunnerRow struct {
	Runner            string         `json:"runner"`
	Dispatches        int            `json:"dispatches"`
	Completed         int            `json:"completed"`
	Resolved          int            `json:"resolved"`
	PassAt1Pct        float64        `json:"pass_at_1_pct"`
	RetryPct          float64        `json:"retry_pct"`
	CacheHitPct       float64        `json:"cache_hit_pct"`
	TokensPerResolved int64          `json:"tokens_per_resolved"`
	TTFTP50MS         int64          `json:"ttft_p50_ms,omitempty"`
	TTFTP95MS         int64          `json:"ttft_p95_ms,omitempty"`
	HopTTFTP50MS      int64          `json:"hop_ttft_p50_ms,omitempty"`
	HopTTFTP95MS      int64          `json:"hop_ttft_p95_ms,omitempty"`
	OTPSP50           float64        `json:"otps_p50,omitempty"`
	OTPSP95           float64        `json:"otps_p95,omitempty"`
	DurationP50MS     int64          `json:"duration_p50_ms"`
	DurationP95MS     int64          `json:"duration_p95_ms"`
	HopP50MS          int64          `json:"hop_p50_ms"`
	HopP95MS          int64          `json:"hop_p95_ms"`
	Usage             meter.Usage    `json:"usage"`
	BilledMicros      meter.MicroUSD `json:"billed_micros"`
	ShadowMicros      meter.MicroUSD `json:"shadow_micros"`
	BilledUSD         string         `json:"billed_usd"`
	ShadowUSD         string         `json:"shadow_usd"`
}

// RunnerReport is the structured result of `claude-code usage --by runner` (schema: 1).
type RunnerReport struct {
	Schema  int         `json:"schema"`
	Zone    string      `json:"zone"`
	Runners []RunnerRow `json:"runners"`
	Refresh *Refresh    `json:"refresh,omitempty"`
}

type dispatchLedgerAgg struct {
	usage       meter.Usage
	billed      meter.MicroUSD
	shadow      meter.MicroUSD
	maxTry      int
	firstAt     time.Time
	firstTTFTMS int64
	hopsMS      []int64
	hopTTFTs    []int64
	otps        []float64
}

type runnerAcc struct {
	row        RunnerRow
	passAt1    int
	retried    int
	durations  []int64
	ttfts      []int64
	hopLatency []int64
	hopTTFTs   []int64
	otps       []float64
}

// RollupByRunner joins dispatch records with ledger rows for per-runner pass@1, retry, cache, latency, and spend.
func RollupByRunner(dispatches []subagents.Dispatch, rows []meter.UsageRow, filter ledger.Filter) []RunnerRow {
	byDisp := indexLedgerByDispatch(rows)
	acc := map[string]*runnerAcc{}
	for _, d := range dispatches {
		if !matchesDispatchFilter(d, filter) {
			continue
		}
		key := cmp.Or(string(d.Route.Runner), "cli")
		a := acc[key]
		if a == nil {
			a = &runnerAcc{row: RunnerRow{Runner: key}}
			acc[key] = a
		}
		foldDispatchRunner(a, d, byDisp[d.ID])
	}
	out := make([]RunnerRow, 0, len(acc))
	for _, a := range acc {
		out = append(out, finalizeRunnerAcc(a))
	}
	slices.SortFunc(out, func(a, b RunnerRow) int {
		return cmp.Or(cmp.Compare(b.Dispatches, a.Dispatches), cmp.Compare(a.Runner, b.Runner))
	})
	return out
}

func indexLedgerByDispatch(rows []meter.UsageRow) map[ids.DispatchID]*dispatchLedgerAgg {
	out := map[ids.DispatchID]*dispatchLedgerAgg{}
	for _, r := range rows {
		if r.Dispatch == "" {
			continue
		}
		agg := out[r.Dispatch]
		if agg == nil {
			agg = &dispatchLedgerAgg{}
			out[r.Dispatch] = agg
		}
		agg.usage = agg.usage.Add(r.Usage)
		b, s := splitRollupSpend(meter.Rollup{Key: meter.RollupKey{Billing: r.Billing}, Spend: r.Spend})
		agg.billed += b
		agg.shadow += s
		agg.maxTry = max(agg.maxTry, r.Try)
		if r.DurationMS > 0 {
			agg.hopsMS = append(agg.hopsMS, r.DurationMS)
		}
		recordRowLatency(agg, r)
	}
	return out
}

// OTPS bounds: post-TTFT intervals under minOTPSDecodeMS are single-chunk flushes, not steady decode.
const (
	minOTPSDecodeMS = 100
	minOTPSTokens   = 16
)

func recordRowLatency(agg *dispatchLedgerAgg, r meter.UsageRow) {
	if r.FirstTokenMS <= 0 {
		return
	}
	agg.hopTTFTs = append(agg.hopTTFTs, r.FirstTokenMS)
	if agg.firstTTFTMS == 0 || (!r.Timestamp.IsZero() && (agg.firstAt.IsZero() || r.Timestamp.Before(agg.firstAt))) {
		agg.firstTTFTMS, agg.firstAt = r.FirstTokenMS, r.Timestamp
	}
	if decodeMS := r.DurationMS - r.FirstTokenMS; r.Usage.OutputTokens >= minOTPSTokens && decodeMS >= minOTPSDecodeMS {
		agg.otps = append(agg.otps, float64(r.Usage.OutputTokens)*1000/float64(decodeMS))
	}
}

func matchesDispatchFilter(d subagents.Dispatch, f ledger.Filter) bool {
	if !f.Since.IsZero() && !d.Time.IsZero() && d.Time.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && !d.Time.IsZero() && d.Time.After(f.Until) {
		return false
	}
	if f.Agent != "" && string(d.Route.Agent) != f.Agent {
		return false
	}
	if f.Provider != "" && string(d.Route.Provider) != f.Provider {
		return false
	}
	return true
}

func foldDispatchRunner(a *runnerAcc, d subagents.Dispatch, agg *dispatchLedgerAgg) {
	a.row.Dispatches++
	done := d.Status.Terminal()
	tries := 1
	if agg != nil && agg.maxTry > tries {
		tries = agg.maxTry
	}
	if done {
		a.row.Completed++
		if d.Status == status.DispatchOK {
			a.row.Resolved++
			if tries <= 1 {
				a.passAt1++
			}
		}
		if tries > 1 || d.Status != status.DispatchOK {
			a.retried++
		}
		if d.DurationMS > 0 {
			a.durations = append(a.durations, d.DurationMS)
		}
		foldDispatchLatency(a, d, agg)
	}
	if agg != nil {
		a.row.Usage = a.row.Usage.Add(agg.usage)
		a.row.BilledMicros += agg.billed
		a.row.ShadowMicros += agg.shadow
		a.hopLatency = append(a.hopLatency, agg.hopsMS...)
		a.hopTTFTs = append(a.hopTTFTs, agg.hopTTFTs...)
		a.otps = append(a.otps, agg.otps...)
		return
	}
	a.row.Usage = a.row.Usage.Add(d.Usage)
	a.row.BilledMicros += d.Spend.USDMicros
	a.row.ShadowMicros += d.Spend.ShadowMicros
}

func foldDispatchLatency(a *runnerAcc, d subagents.Dispatch, agg *dispatchLedgerAgg) {
	ttft := d.FirstTokenMS
	if ttft <= 0 && agg != nil {
		ttft = agg.firstTTFTMS
	}
	if ttft > 0 {
		a.ttfts = append(a.ttfts, ttft)
	}
	decodeMS := d.DurationMS - d.FirstTokenMS
	if (agg == nil || len(agg.otps) == 0) && d.Usage.OutputTokens >= minOTPSTokens && d.FirstTokenMS > 0 && decodeMS >= minOTPSDecodeMS {
		a.otps = append(a.otps, float64(d.Usage.OutputTokens)*1000/float64(decodeMS))
	}
}

func finalizeRunnerAcc(a *runnerAcc) RunnerRow {
	r := a.row
	if r.Completed > 0 {
		r.PassAt1Pct = round1(100 * float64(a.passAt1) / float64(r.Completed))
		r.RetryPct = round1(100 * float64(a.retried) / float64(r.Completed))
	}
	if denom := r.Usage.InputTokens + r.Usage.CacheReadTokens; denom > 0 {
		r.CacheHitPct = round1(100 * float64(r.Usage.CacheReadTokens) / float64(denom))
	}
	if r.Resolved > 0 {
		r.TokensPerResolved = r.Usage.TotalTokens() / int64(r.Resolved)
	}
	r.TTFTP50MS, r.TTFTP95MS = percentileMS(a.ttfts, 50), percentileMS(a.ttfts, 95)
	r.HopTTFTP50MS, r.HopTTFTP95MS = percentileMS(a.hopTTFTs, 50), percentileMS(a.hopTTFTs, 95)
	r.OTPSP50, r.OTPSP95 = round1(percentileFloat(a.otps, 50)), round1(percentileFloat(a.otps, 95))
	r.DurationP50MS, r.DurationP95MS = percentileMS(a.durations, 50), percentileMS(a.durations, 95)
	r.HopP50MS, r.HopP95MS = percentileMS(a.hopLatency, 50), percentileMS(a.hopLatency, 95)
	r.BilledUSD, r.ShadowUSD = r.BilledMicros.FormatUSD(), r.ShadowMicros.FormatUSD()
	return r
}

func percentileFloat(vals []float64, p int) float64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := slices.Clone(vals)
	slices.Sort(sorted)
	idx := (len(sorted)*p + 99) / 100
	idx = max(1, min(idx, len(sorted)))
	return sorted[idx-1]
}

func percentileMS(vals []int64, p int) int64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := slices.Clone(vals)
	slices.Sort(sorted)
	idx := (len(sorted)*p + 99) / 100
	idx = max(1, min(idx, len(sorted)))
	return sorted[idx-1]
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// FormatRunnerTable renders per-runner Harbor/terminal_bench telemetry inside maxWidth columns.
func FormatRunnerTable(rows []RunnerRow, maxWidth int, theme ansi.Theme) string {
	if maxWidth <= 0 {
		maxWidth = 80
	}
	tableRows := make([][]string, 0, len(rows))
	for _, r := range rows {
		spend := r.BilledUSD
		if r.BilledMicros == 0 && r.ShadowMicros > 0 {
			spend = r.ShadowUSD + "s"
		}
		tableRows = append(tableRows, []string{
			r.Runner,
			strconv.Itoa(r.Dispatches),
			fmt.Sprintf("%.0f%%", r.PassAt1Pct),
			fmt.Sprintf("%.0f%%", r.CacheHitPct),
			formatCompactTokens(r.TokensPerResolved),
			formatOptionalDuration(r.TTFTP50MS),
			formatP50P95(r.DurationP50MS, r.DurationP95MS),
			formatOptionalOTPS(r.OTPSP50),
			spend,
		})
	}
	return ansi.Table{
		Columns:  []string{"RUNNER", "RUNS", "PASS@1", "CACHE%", "TOK/OK", "TTFT", "P50/P95", "OTPS", "SPEND"},
		Rows:     tableRows,
		MaxWidth: maxWidth,
		Theme:    theme,
	}.Render()
}

func formatOptionalDuration(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return formatShortDuration(ms)
}

func formatOptionalOTPS(otps float64) string {
	if otps <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f/s", otps)
}

func formatP50P95(p50, p95 int64) string {
	if p50 == 0 && p95 == 0 {
		return "-"
	}
	return formatShortDuration(p50) + "/" + formatShortDuration(p95)
}

func formatShortDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	d := time.Duration(ms) * time.Millisecond
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// FormatRunnerJSON encodes a RunnerReport as indented JSON (schema: 1).
func FormatRunnerJSON(rep RunnerReport) ([]byte, error) {
	if rep.Schema == 0 {
		rep.Schema = RunnerReportSchemaVersion
	}
	if rep.Runners == nil {
		rep.Runners = []RunnerRow{}
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("usage: marshal runner report: %w", err)
	}
	return append(data, '\n'), nil
}
