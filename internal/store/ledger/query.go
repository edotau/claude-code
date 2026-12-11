package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
)

// defaultRecentLimit bounds Recent queries when a non-positive limit is passed.
const defaultRecentLimit = 100

// Filter selects usage rows by time window and attribute equality.
type Filter struct {
	Since    time.Time
	Until    time.Time
	Agent    string
	Provider string
	Profile  string
	Model    string
	Billing  meter.Billing
	Source   meter.Source
	// Zone is the zone whose calendar days Rollups groups by; nil keeps the stored UTC day.
	Zone *time.Location
}

// dayBucketSQL is the stored UTC day, or a bucket no local midnight can split when days are regrouped in another
// zone: a quarter hour for the usual offsets, one minute for a zone whose offset is not a whole quarter hour.
func dayBucketSQL(zone *time.Location) string {
	if zone == nil || zone == time.UTC {
		return "day"
	}
	if _, offset := time.Now().In(zone).Zone(); offset%900 != 0 {
		return "substr(ts, 1, 16)"
	}
	return "substr(ts, 1, 14) || CAST(CAST(substr(ts, 15, 2) AS INTEGER) / 15 AS TEXT)"
}

// Rollups groups matching usage rows by (day, agent, provider, profile, model, billing).
func (s *Store) Rollups(ctx context.Context, f Filter) ([]meter.Rollup, error) {
	out, _, _, err := s.RollupsTotals(ctx, f)
	return out, err
}

// rollupColumnsSQL follows the bucket expression; the last column is the group's distinct price-ref count.
const rollupColumnsSQL = `	COALESCE(agent, ''),
	COALESCE(provider, ''),
	COALESCE(profile, ''),
	COALESCE(model, ''),
	COALESCE(billing, ''),
	COALESCE(SUM(input_tokens), 0),
	COALESCE(SUM(output_tokens), 0),
	COALESCE(SUM(cache_read), 0),
	COALESCE(SUM(cache_write), 0),
	COALESCE(SUM(reasoning), 0),
	COALESCE(SUM(requests), 0),
	COALESCE(SUM(usd_micros), 0),
	COALESCE(SUM(shadow_micros), 0),
	COALESCE(MIN(ts), ''),
	COALESCE(MAX(ts), ''),
	CASE WHEN COUNT(DISTINCT NULLIF(price_ref, '')) = 1 THEN MAX(price_ref) ELSE '' END,
	COALESCE(MAX(estimated), 0),
	COUNT(DISTINCT NULLIF(price_ref, ''))`

// RollupsTotals returns the Rollups of f plus the summed usage and spend of every matching row, from one table scan.
func (s *Store) RollupsTotals(ctx context.Context, f Filter) ([]meter.Rollup, meter.Usage, meter.Spend, error) {
	if s == nil || s.db == nil {
		return nil, meter.Usage{}, meter.Spend{}, errors.New("ledger: nil store")
	}
	where, args := buildWhere(f)
	bucket := dayBucketSQL(f.Zone)
	query := "SELECT " + bucket + " AS bucket," + rollupColumnsSQL + " FROM usage_rows" + where + `
GROUP BY bucket, agent, provider, profile, model, billing
ORDER BY bucket DESC, provider ASC, profile ASC, model ASC, agent ASC, billing ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, meter.Usage{}, meter.Spend{}, fmt.Errorf("ledger: query rollups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		out   []meter.Rollup
		total totals
	)
	for rows.Next() {
		ru, refs, err := scanRollup(rows)
		if err != nil {
			return nil, meter.Usage{}, meter.Spend{}, err
		}
		total.add(ru, refs)
		out = append(out, ru)
	}
	if err := rows.Err(); err != nil {
		return nil, meter.Usage{}, meter.Spend{}, err
	}
	return regroupDays(out, f.Zone), total.usage, total.spend(), nil
}

// totals folds rollups into the sums of every row; refs is how many distinct price refs each rollup held.
type totals struct {
	usage    meter.Usage
	usd, shd meter.MicroUSD
	billings map[meter.Billing]struct{}
	priceRef map[string]struct{}
	manyRefs bool
	est      bool
}

func (t *totals) add(ru meter.Rollup, refs int) {
	t.usage = t.usage.Add(ru.Usage)
	t.usd += ru.Spend.USDMicros
	t.shd += ru.Spend.ShadowMicros
	t.est = t.est || ru.Spend.Estimated
	if b := ru.Key.Billing; b != "" {
		if t.billings == nil {
			t.billings = map[meter.Billing]struct{}{}
		}
		t.billings[b] = struct{}{}
	}
	switch {
	case refs > 1:
		t.manyRefs = true
	case refs == 1:
		if t.priceRef == nil {
			t.priceRef = map[string]struct{}{}
		}
		t.priceRef[ru.Spend.PriceRef] = struct{}{}
	}
}

// spend matches the old SQL totals: billing is the single billing or unknown, the price ref is the single ref or empty.
func (t *totals) spend() meter.Spend {
	sp := meter.Spend{USDMicros: t.usd, ShadowMicros: t.shd, Estimated: t.est}
	for b := range t.billings {
		sp.Billing = b
	}
	if len(t.billings) > 1 {
		sp.Billing = meter.BillingUnknown
	}
	if !t.manyRefs && len(t.priceRef) == 1 {
		for ref := range t.priceRef {
			sp.PriceRef = ref
		}
	}
	return sp
}

func scanRollup(rows *sql.Rows) (ru meter.Rollup, refs int, err error) {
	var (
		billing, minTS, maxTS, priceRef string
		usdMicros, shadowMicro          int64
		estimated                       bool
	)
	err = rows.Scan(
		&ru.Key.Day,
		&ru.Key.Agent,
		&ru.Key.Provider,
		&ru.Key.Profile,
		&ru.Key.Model,
		&billing,
		&ru.Usage.InputTokens,
		&ru.Usage.OutputTokens,
		&ru.Usage.CacheReadTokens,
		&ru.Usage.CacheWriteTokens,
		&ru.Usage.ReasoningTokens,
		&ru.Usage.Requests,
		&usdMicros,
		&shadowMicro,
		&minTS,
		&maxTS,
		&priceRef,
		&estimated,
		&refs,
	)
	if err != nil {
		return meter.Rollup{}, 0, fmt.Errorf("ledger: scan rollup: %w", err)
	}
	ru.Key.Billing = meter.Billing(billing)
	ru.Spend = meter.Spend{
		USDMicros:    meter.MicroUSD(usdMicros),
		ShadowMicros: meter.MicroUSD(shadowMicro),
		Billing:      meter.Billing(billing),
		PriceRef:     priceRef,
		Estimated:    estimated,
	}
	ru.FirstAt = parseTS(minTS)
	ru.LastAt = parseTS(maxTS)
	return ru, refs, nil
}

// A summed price ref is the one value all priced rows share, else empty; estimated is true when any row is.
const totalsColumnsSQL = `
SELECT
	COALESCE(SUM(input_tokens), 0),
	COALESCE(SUM(output_tokens), 0),
	COALESCE(SUM(cache_read), 0),
	COALESCE(SUM(cache_write), 0),
	COALESCE(SUM(reasoning), 0),
	COALESCE(SUM(requests), 0),
	COALESCE(SUM(usd_micros), 0),
	COALESCE(SUM(shadow_micros), 0),
	COUNT(DISTINCT CASE WHEN billing IS NOT NULL AND billing != '' THEN billing END),
	COALESCE(MAX(CASE WHEN billing IS NOT NULL AND billing != '' THEN billing END), ''),
	CASE WHEN COUNT(DISTINCT NULLIF(price_ref, '')) = 1 THEN MAX(price_ref) ELSE '' END,
	COALESCE(MAX(estimated), 0)
FROM usage_rows`

// Totals returns the summed token usage and spend across all rows matching f.
func (s *Store) Totals(ctx context.Context, f Filter) (meter.Usage, meter.Spend, error) {
	if s == nil || s.db == nil {
		return meter.Usage{}, meter.Spend{}, errors.New("ledger: nil store")
	}
	where, args := buildWhere(f)
	var (
		usage                  meter.Usage
		usdMicros, shadowMicro int64
		distinctBillings       int
		singleBilling          string
		priceRef               string
		estimated              bool
	)
	err := s.db.QueryRowContext(ctx, totalsColumnsSQL+where, args...).Scan(
		&usage.InputTokens,
		&usage.OutputTokens,
		&usage.CacheReadTokens,
		&usage.CacheWriteTokens,
		&usage.ReasoningTokens,
		&usage.Requests,
		&usdMicros,
		&shadowMicro,
		&distinctBillings,
		&singleBilling,
		&priceRef,
		&estimated,
	)
	if err != nil {
		return meter.Usage{}, meter.Spend{}, fmt.Errorf("ledger: query totals: %w", err)
	}
	spend := meter.Spend{
		USDMicros:    meter.MicroUSD(usdMicros),
		ShadowMicros: meter.MicroUSD(shadowMicro),
		PriceRef:     priceRef,
		Estimated:    estimated,
	}
	if distinctBillings == 1 {
		spend.Billing = meter.Billing(singleBilling)
	} else if distinctBillings > 1 {
		spend.Billing = meter.BillingUnknown
	}
	return usage, spend, nil
}

// Recent returns up to limit matching usage rows ordered from newest to oldest.
func (s *Store) Recent(ctx context.Context, f Filter, limit int) ([]meter.UsageRow, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("ledger: nil store")
	}
	if limit <= 0 {
		limit = defaultRecentLimit
	}
	where, args := buildWhere(f)
	args = append(args, limit)
	query := `
SELECT
	id, ts, source, COALESCE(agent, ''), COALESCE(provider, ''), COALESCE(profile, ''),
	COALESCE(model, ''), COALESCE(billing, ''),
	COALESCE(input_tokens, 0), COALESCE(output_tokens, 0), COALESCE(cache_read, 0),
	COALESCE(cache_write, 0), COALESCE(reasoning, 0), COALESCE(requests, 0),
	COALESCE(usd_micros, 0), COALESCE(shadow_micros, 0),
	COALESCE(run_id, ''), COALESCE(dispatch_id, ''), COALESCE(session_id, ''),
	COALESCE(duration_ms, 0), COALESCE(tries_json, ''), COALESCE(losses_json, ''),
	COALESCE(price_ref, ''), COALESCE(estimated, 0), COALESCE(try, 0)
FROM usage_rows` + where + `
ORDER BY ts DESC, id DESC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: query recent: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []meter.UsageRow
	for rows.Next() {
		row, err := scanUsageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func scanUsageRow(rows *sql.Rows) (meter.UsageRow, error) {
	var (
		row                                    meter.UsageRow
		ts, source, billing, runID, dispatchID string
		usdMicros, shadowMicros                int64
		triesJSON, lossesJSON, priceRef        string
		estimated                              bool
	)
	err := rows.Scan(
		&row.ID, &ts, &source, &row.Agent, &row.Provider, &row.Profile,
		&row.Model, &billing,
		&row.Usage.InputTokens, &row.Usage.OutputTokens, &row.Usage.CacheReadTokens,
		&row.Usage.CacheWriteTokens, &row.Usage.ReasoningTokens, &row.Usage.Requests,
		&usdMicros, &shadowMicros,
		&runID, &dispatchID, &row.SessionID,
		&row.DurationMS, &triesJSON, &lossesJSON,
		&priceRef, &estimated, &row.Try,
	)
	if err != nil {
		return meter.UsageRow{}, fmt.Errorf("ledger: scan usage row: %w", err)
	}
	row.Schema = SchemaVersion
	row.Timestamp = parseTS(ts)
	row.Source = meter.Source(source)
	row.Billing = meter.Billing(billing)
	row.Spend = meter.Spend{
		USDMicros:    meter.MicroUSD(usdMicros),
		ShadowMicros: meter.MicroUSD(shadowMicros),
		Billing:      meter.Billing(billing),
		PriceRef:     priceRef,
		Estimated:    estimated,
	}
	row.Run = ids.RunID(runID)
	row.Dispatch = ids.DispatchID(dispatchID)
	if err := unmarshalOptionalSlice(triesJSON, &row.Tries); err != nil {
		return meter.UsageRow{}, fmt.Errorf("ledger: decode tries for %q: %w", row.ID, err)
	}
	if row.Usage.Requests > 0 && len(row.Tries) > 0 {
		row.FirstTokenMS = row.Tries[len(row.Tries)-1].FirstTokenMS
	}
	if err := unmarshalOptionalSlice(lossesJSON, &row.Losses); err != nil {
		return meter.UsageRow{}, fmt.Errorf("ledger: decode losses for %q: %w", row.ID, err)
	}
	return row, nil
}

func unmarshalOptionalSlice[T any](raw string, dst *[]T) error {
	if raw == "" {
		return nil
	}
	return json.Unmarshal([]byte(raw), dst)
}

func buildWhere(f Filter) (string, []any) {
	var (
		clauses []string
		args    []any
	)
	// day is the UTC date of ts (rowArgs) and the only indexed time column: its bound turns a full scan into a range.
	if !f.Since.IsZero() {
		clauses = append(clauses, "day >= ?", "ts >= ?")
		args = append(args, f.Since.UTC().Format(meter.DayLayout), formatTS(f.Since))
	}
	if !f.Until.IsZero() {
		clauses = append(clauses, "day <= ?", "ts <= ?")
		args = append(args, f.Until.UTC().Format(meter.DayLayout), formatTS(f.Until))
	}
	clauses, args = appendEq(clauses, args, "agent", f.Agent)
	clauses, args = appendEq(clauses, args, "provider", f.Provider)
	clauses, args = appendEq(clauses, args, "profile", f.Profile)
	clauses, args = appendEq(clauses, args, "model", f.Model)
	clauses, args = appendEq(clauses, args, "billing", string(f.Billing))
	clauses, args = appendEq(clauses, args, "source", string(f.Source))
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func appendEq(clauses []string, args []any, col, val string) ([]string, []any) {
	if val == "" {
		return clauses, args
	}
	return append(clauses, col+" = ?"), append(args, val)
}
