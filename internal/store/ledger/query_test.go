package ledger

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
)

func TestRollupFiltersAndTotals(t *testing.T) {
	dbPath, logPath := seed(t)
	st := openRO(t, dbPath, logPath)
	ctx := context.Background()
	filters := []struct {
		name string
		f    Filter
		want int
	}{
		{"day", Filter{Since: day2}, 1},
		{"agent", Filter{Agent: "alpha"}, 2},
		{"provider", Filter{Provider: "globex"}, 1},
		{"model", Filter{Model: "m-small"}, 2},
		{"agent+model", Filter{Agent: "alpha", Model: "m-small"}, 1},
		{"no match", Filter{Provider: "initech"}, 0},
	}
	for _, tc := range filters {
		got, err := st.Rollups(ctx, tc.f)
		if err != nil || len(got) != tc.want {
			t.Errorf("Rollups(%s) = %d groups, %v; want %d", tc.name, len(got), err, tc.want)
		}
	}

	// Mixed billing sums to unknown; only api rows contribute real spend.
	_, spend, err := st.Totals(ctx, Filter{})
	if err != nil {
		t.Fatalf("Totals: %v", err)
	}
	if spend.Billing != meter.BillingUnknown || spend.USDMicros != 220 || spend.ShadowMicros != 700 {
		t.Fatalf("Totals spend = %+v; want unknown billing, usd 220, shadow 700", spend)
	}
}
