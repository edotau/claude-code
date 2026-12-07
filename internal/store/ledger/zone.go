package ledger

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// regroupDays turns quarter-hour buckets (see dayBucketSQL) into days of zone and merges the rollups that share a key.
func regroupDays(in []meter.Rollup, zone *time.Location) []meter.Rollup {
	if zone == nil || zone == time.UTC {
		return in
	}
	index := make(map[meter.RollupKey]int, len(in))
	out := make([]meter.Rollup, 0, len(in))
	for _, ru := range in {
		ru.Key.Day = zoneDay(ru.Key.Day, zone)
		i, seen := index[ru.Key]
		if !seen {
			index[ru.Key] = len(out)
			out = append(out, ru)
			continue
		}
		out[i] = mergeRollup(out[i], ru)
	}
	slices.SortStableFunc(out, func(a, b meter.Rollup) int {
		return cmp.Or(cmp.Compare(b.Key.Day, a.Key.Day), cmp.Compare(a.Key.Provider, b.Key.Provider),
			cmp.Compare(a.Key.Profile, b.Key.Profile), cmp.Compare(a.Key.Model, b.Key.Model),
			cmp.Compare(a.Key.Agent, b.Key.Agent), cmp.Compare(a.Key.Billing, b.Key.Billing))
	})
	return out
}

// zoneDay maps a "YYYY-MM-DDTHH:Q" bucket (Q is the quarter of the hour) or a "YYYY-MM-DDTHH:MM" minute bucket to
// its calendar day in zone.
func zoneDay(bucket string, zone *time.Location) string {
	if minute, err := time.Parse("2006-01-02T15:04", bucket); err == nil {
		return minute.In(zone).Format(meter.DayLayout)
	}
	if len(bucket) != 15 {
		return bucket
	}
	quarter, err := strconv.Atoi(bucket[14:])
	if err != nil {
		return bucket
	}
	start, err := time.Parse("2006-01-02T15", bucket[:13])
	if err != nil {
		return bucket
	}
	return start.Add(time.Duration(quarter) * 15 * time.Minute).In(zone).Format(meter.DayLayout)
}

func mergeRollup(a, b meter.Rollup) meter.Rollup {
	a.Usage = a.Usage.Add(b.Usage)
	a.Spend = a.Spend.Add(b.Spend)
	if a.FirstAt.IsZero() || (!b.FirstAt.IsZero() && b.FirstAt.Before(a.FirstAt)) {
		a.FirstAt = b.FirstAt
	}
	if b.LastAt.After(a.LastAt) {
		a.LastAt = b.LastAt
	}
	return a
}
