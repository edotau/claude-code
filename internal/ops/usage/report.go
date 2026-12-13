package usage

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// ReportSchemaVersion is the JSON schema version of CostReport.
const ReportSchemaVersion = 1

// GroupDimension names a dimension by which rollups are aggregated.
type GroupDimension string

// Supported grouping dimensions.
const (
	GroupByDay      GroupDimension = "day"
	GroupByAgent    GroupDimension = "agent"
	GroupByProvider GroupDimension = "provider"
	GroupByProfile  GroupDimension = "profile"
	GroupByModel    GroupDimension = "model"
)

// GroupRow holds aggregated token usage and billed vs shadow spend for one group key.
type GroupRow struct {
	Dimension    GroupDimension   `json:"dimension"`
	Key          string           `json:"key"`
	Usage        meter.Usage      `json:"usage"`
	Spend        meter.Spend      `json:"spend"`
	BilledMicros meter.MicroUSD   `json:"billed_micros"`
	ShadowMicros meter.MicroUSD   `json:"shadow_micros"`
	BilledUSD    string           `json:"billed_usd"`
	ShadowUSD    string           `json:"shadow_usd"`
	Limit        *meter.LimitEval `json:"limit,omitempty"` // trace groups only: reading against a limit, report only
	Tries        []TryRow         `json:"tries,omitempty"` // dispatch groups only: set when two or more tries made calls
}

// TryRow is one try's share of a dispatch group, from the proxy rows that name their try.
type TryRow struct {
	Try          int            `json:"try"`
	Usage        meter.Usage    `json:"usage"`
	BilledMicros meter.MicroUSD `json:"billed_micros"`
	ShadowMicros meter.MicroUSD `json:"shadow_micros"`
}

// QuotaRow is one subscription quota window (provider plan usage), carried alongside spend rows.
type QuotaRow struct {
	Provider    string  `json:"provider"`
	Group       string  `json:"group,omitempty"`
	Account     string  `json:"account,omitempty"`
	Plan        string  `json:"plan,omitempty"`
	Window      string  `json:"window,omitempty"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    string  `json:"resets_at,omitempty"`
	Resets      string  `json:"resets,omitempty"`
	State       string  `json:"state,omitempty"`
	Note        string  `json:"note,omitempty"`
}

// CostReport is the structured result of a usage and cost query (schema: 1).
type CostReport struct {
	Schema       int            `json:"schema"`
	GeneratedAt  time.Time      `json:"generated_at"`
	Since        time.Time      `json:"since,omitzero"`
	Until        time.Time      `json:"until,omitzero"`
	Zone         string         `json:"zone,omitempty"` // the zone whose calendar days ByDay and Rollups use
	Refresh      *Refresh       `json:"refresh,omitempty"`
	Usage        meter.Usage    `json:"usage"`
	Spend        meter.Spend    `json:"spend"`
	BilledMicros meter.MicroUSD `json:"billed_micros"`
	ShadowMicros meter.MicroUSD `json:"shadow_micros"`
	BilledUSD    string         `json:"billed_usd"`
	ShadowUSD    string         `json:"shadow_usd"`
	Rollups      []meter.Rollup `json:"rollups"`
	ByDay        []GroupRow     `json:"by_day"`
	ByAgent      []GroupRow     `json:"by_agent"`
	ByProvider   []GroupRow     `json:"by_provider"`
	ByProfile    []GroupRow     `json:"by_profile"`
	ByModel      []GroupRow     `json:"by_model"`
	Quotas       []QuotaRow     `json:"quotas,omitempty"`
}

// Report queries rollups and totals from ledgerStore and builds a multi-dimensional CostReport.
func Report(ctx context.Context, ledgerStore *ledger.Store, filter ledger.Filter) (CostReport, error) {
	if ledgerStore == nil {
		return CostReport{}, errors.New("usage: nil ledger store")
	}
	rollups, totUsage, totSpend, err := ledgerStore.RollupsTotals(ctx, filter)
	if err != nil {
		return CostReport{}, err
	}
	if rollups == nil {
		rollups = []meter.Rollup{}
	}
	billed, shadow := sumBilledAndShadow(rollups, totSpend)
	return CostReport{
		Schema:       ReportSchemaVersion,
		GeneratedAt:  time.Now().UTC(),
		Since:        filter.Since,
		Until:        filter.Until,
		Zone:         ZoneName(filter.Zone, time.Now()),
		Usage:        totUsage,
		Spend:        totSpend,
		BilledMicros: billed,
		ShadowMicros: shadow,
		BilledUSD:    billed.FormatUSD(),
		ShadowUSD:    shadow.FormatUSD(),
		Rollups:      rollups,
		ByDay:        groupRollups(rollups, GroupByDay, func(k meter.RollupKey) string { return k.Day }),
		ByAgent:      groupRollups(rollups, GroupByAgent, func(k meter.RollupKey) string { return k.Agent }),
		ByProvider:   groupRollups(rollups, GroupByProvider, func(k meter.RollupKey) string { return k.Provider }),
		ByProfile:    groupRollups(rollups, GroupByProfile, profileGroupKey),
		ByModel:      groupRollups(rollups, GroupByModel, func(k meter.RollupKey) string { return k.Model }),
	}, nil
}

func profileGroupKey(k meter.RollupKey) string {
	if k.Provider != "" && k.Profile != "" && k.Provider != k.Profile {
		return k.Provider + "·" + k.Profile
	}
	if k.Profile != "" {
		return k.Profile
	}
	return k.Provider
}

func splitRollupSpend(ru meter.Rollup) (billed, shadow meter.MicroUSD) {
	if ru.Key.Billing == meter.BillingSubscription || ru.Key.Billing == meter.BillingFree {
		if ru.Spend.ShadowMicros > 0 {
			return 0, ru.Spend.ShadowMicros
		}
		return 0, ru.Spend.USDMicros
	}
	if ru.Spend.USDMicros > 0 {
		return ru.Spend.USDMicros, 0
	}
	return 0, ru.Spend.ShadowMicros
}

func sumBilledAndShadow(rollups []meter.Rollup, totSpend meter.Spend) (billed, shadow meter.MicroUSD) {
	if len(rollups) == 0 {
		return totSpend.USDMicros, totSpend.ShadowMicros
	}
	for _, ru := range rollups {
		b, s := splitRollupSpend(ru)
		billed += b
		shadow += s
	}
	return billed, shadow
}

func groupRollups(
	rollups []meter.Rollup,
	dim GroupDimension,
	keyFn func(meter.RollupKey) string,
) []GroupRow {
	index := make(map[string]int)
	out := make([]GroupRow, 0)
	for _, ru := range rollups {
		key := strings.TrimSpace(keyFn(ru.Key))
		if key == "" {
			key = "unknown"
		}
		b, s := splitRollupSpend(ru)
		idx, exists := index[key]
		if !exists {
			idx = len(out)
			index[key] = idx
			out = append(out, GroupRow{Dimension: dim, Key: key})
		}
		row := &out[idx]
		row.Usage = row.Usage.Add(ru.Usage)
		row.Spend = row.Spend.Add(ru.Spend)
		row.BilledMicros += b
		row.ShadowMicros += s
		row.BilledUSD = row.BilledMicros.FormatUSD()
		row.ShadowUSD = row.ShadowMicros.FormatUSD()
	}
	sortGroupRows(out, dim)
	return out
}

func sortGroupRows(rows []GroupRow, dim GroupDimension) {
	slices.SortFunc(rows, func(a, b GroupRow) int {
		if dim == GroupByDay {
			return strings.Compare(b.Key, a.Key)
		}
		return cmp.Or(
			cmp.Compare(b.BilledMicros, a.BilledMicros),
			cmp.Compare(b.ShadowMicros, a.ShadowMicros),
			cmp.Compare(b.Usage.TotalTokens(), a.Usage.TotalTokens()),
			strings.Compare(a.Key, b.Key),
		)
	})
}

// ZoneName names zone as an abbreviation with its UTC offset at now ("EST -0500"); nil is UTC.
func ZoneName(zone *time.Location, now time.Time) string {
	if zone == nil {
		zone = time.UTC
	}
	return now.In(zone).Format("MST -0700")
}
