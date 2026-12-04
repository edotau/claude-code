package ledger

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

var (
	day1 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	day2 = day1.Add(24 * time.Hour)
)

// fixtureRows covers one merged key (a+b), a sibling model on the same day, and a subscription row on the next day.
func fixtureRows() []meter.UsageRow {
	return []meter.UsageRow{
		{ID: "wire:a", Timestamp: day1, Source: meter.SourceWire, Agent: "alpha", Provider: "acme", Model: "m-small",
			Billing: meter.BillingAPI, Usage: meter.Usage{InputTokens: 10, Requests: 1}, Spend: meter.Spend{USDMicros: 100}},
		{ID: "wire:b", Timestamp: day1.Add(time.Minute), Source: meter.SourceWire, Agent: "alpha", Provider: "acme",
			Model: "m-small", Billing: meter.BillingAPI, Usage: meter.Usage{InputTokens: 5, Requests: 1},
			Spend: meter.Spend{USDMicros: 50}},
		{ID: "wire:c", Timestamp: day1, Source: meter.SourceWire, Agent: "alpha", Provider: "acme", Model: "m-large",
			Billing: meter.BillingAPI, Usage: meter.Usage{InputTokens: 7, Requests: 1}, Spend: meter.Spend{USDMicros: 70}},
		// A subscription row arrives carrying a list price; the ledger must move it to shadow, never charge it.
		{ID: "wire:d", Timestamp: day2, Source: meter.SourceWire, Agent: "beta", Provider: "globex", Model: "m-small",
			Billing: meter.BillingSubscription, Usage: meter.Usage{InputTokens: 3, Requests: 1},
			Spend: meter.Spend{USDMicros: 700}},
	}
}

// seed writes every fixture row (and a duplicate of the first) through a writable store, then closes it.
func seed(t *testing.T) (dbPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath, logPath = filepath.Join(dir, "usage.db"), filepath.Join(dir, "usage.jsonl")
	ctx := context.Background()
	st, err := Open(ctx, dbPath, logPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rows := fixtureRows()
	dup := rows[0]
	dup.Usage.InputTokens = 9999 // an id is immutable: the first row under it wins
	for _, row := range append(rows, dup) {
		if err := st.AppendAndIndex(ctx, row); err != nil {
			t.Fatalf("AppendAndIndex(%s): %v", row.ID, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return dbPath, logPath
}

func openRO(t *testing.T, dbPath, logPath string) *Store {
	t.Helper()
	st, err := OpenReadOnly(context.Background(), dbPath, logPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOpenReadOnlyBoundaries(t *testing.T) {
	dbPath, logPath := seed(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if st, err := OpenReadOnly(ctx, dbPath, logPath); !errors.Is(err, context.Canceled) || st != nil {
		t.Fatalf("OpenReadOnly(canceled) = %v, %v; want nil, context.Canceled", st, err)
	}
	missing := filepath.Join(t.TempDir(), "absent.db")
	if _, err := OpenReadOnly(context.Background(), missing, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly(missing) err = %v; want os.ErrNotExist", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a read-only open must not create the index: stat err = %v", err)
	}
	// A read-only store refuses writes rather than silently dropping them.
	ro := openRO(t, dbPath, "")
	row := fixtureRows()[0]
	row.ID = "wire:ro"
	if err := ro.AppendAndIndex(context.Background(), row); err == nil {
		t.Fatal("AppendAndIndex on a read-only store succeeded")
	}
}

func TestRollupsByDayAgentProviderModel(t *testing.T) {
	dbPath, logPath := seed(t)
	st := openRO(t, dbPath, logPath)
	ctx := context.Background()
	all, err := st.Rollups(ctx, Filter{})
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	// Ordered day DESC, then provider, profile, model, agent, billing.
	want := []struct {
		key        meter.RollupKey
		input      int64
		usd, shade meter.MicroUSD
	}{
		{meter.RollupKey{Day: "2026-01-03", Agent: "beta", Provider: "globex", Model: "m-small",
			Billing: meter.BillingSubscription}, 3, 0, 700},
		{meter.RollupKey{Day: "2026-01-02", Agent: "alpha", Provider: "acme", Model: "m-large",
			Billing: meter.BillingAPI}, 7, 70, 0},
		{meter.RollupKey{Day: "2026-01-02", Agent: "alpha", Provider: "acme", Model: "m-small",
			Billing: meter.BillingAPI}, 15, 150, 0},
	}
	if len(all) != len(want) {
		t.Fatalf("Rollups = %d groups, want %d: %+v", len(all), len(want), all)
	}
	for i, w := range want {
		got := all[i]
		if got.Key != w.key || got.Usage.InputTokens != w.input || got.Spend.USDMicros != w.usd ||
			got.Spend.ShadowMicros != w.shade {
			t.Errorf("rollup[%d] = %+v %+v %+v; want key %+v input %d usd %d shadow %d",
				i, got.Key, got.Usage, got.Spend, w.key, w.input, w.usd, w.shade)
		}
	}
	merged := all[2]
	if !merged.FirstAt.Equal(day1) || !merged.LastAt.Equal(day1.Add(time.Minute)) {
		t.Errorf("merged window = %v..%v; want %v..%v", merged.FirstAt, merged.LastAt, day1, day1.Add(time.Minute))
	}
}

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

func TestSubscriptionRowsNeverCharge(t *testing.T) {
	dbPath, logPath := seed(t)
	st := openRO(t, dbPath, logPath)
	rows, err := st.Recent(context.Background(), Filter{Billing: meter.BillingSubscription}, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Recent(subscription) = %d rows, %v; want 1", len(rows), err)
	}
	if got := rows[0].Spend; got.USDMicros != 0 || got.ShadowMicros != 700 || got.Billing != meter.BillingSubscription {
		t.Fatalf("subscription spend = %+v; want usd 0, shadow 700", got)
	}
}

func TestDuplicateIDsAreIdempotent(t *testing.T) {
	dbPath, logPath := seed(t)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	// The duplicate was neither indexed nor logged.
	if lines := bytes.Count(raw, []byte("\n")); lines != len(fixtureRows()) {
		t.Fatalf("log has %d lines, want %d", lines, len(fixtureRows()))
	}
	// Recent orders newest first, so wire:b precedes wire:a; wire:a keeps the first write's 10 input tokens.
	rows, err := openRO(t, dbPath, logPath).Recent(context.Background(), Filter{Agent: "alpha", Model: "m-small"}, 0)
	if err != nil || len(rows) != 2 || rows[1].ID != "wire:a" || rows[1].Usage.InputTokens != 10 {
		t.Fatalf("Recent = %+v, %v; want [wire:b wire:a] with wire:a at 10 input tokens", rows, err)
	}
}

func TestFollowRebuildsSameRollups(t *testing.T) {
	dbPath, logPath := seed(t)
	ctx := context.Background()
	rebuilt, err := Open(ctx, filepath.Join(t.TempDir(), "rebuilt.db"), logPath)
	if err != nil {
		t.Fatalf("Open rebuilt: %v", err)
	}
	t.Cleanup(func() { _ = rebuilt.Close() })
	// The first Follow indexes every logged row; the second finds the cursor at the end and does nothing.
	for i, want := range []int{len(fixtureRows()), 0} {
		if n, err := rebuilt.Follow(ctx); err != nil || n != want {
			t.Fatalf("Follow #%d = %d, %v; want %d", i+1, n, err, want)
		}
	}
	a := rollups(t, openRO(t, dbPath, logPath))
	b := rollups(t, rebuilt)
	if len(a) != len(b) {
		t.Fatalf("rollups: %d vs rebuilt %d", len(a), len(b))
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Usage != b[i].Usage || a[i].Spend != b[i].Spend {
			t.Errorf("rollup[%d] differs after rebuild: %+v vs %+v", i, a[i], b[i])
		}
	}
}

func rollups(t *testing.T, st *Store) []meter.Rollup {
	t.Helper()
	out, err := st.Rollups(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	return out
}
