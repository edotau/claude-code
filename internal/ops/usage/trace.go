package usage

import (
	"cmp"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/observe/budget"
)

// Trace dimensions: usage summed above the dispatch, by the trace ids of the dispatch record.
const (
	GroupByRun      GroupDimension = "run"
	GroupByOrder    GroupDimension = "order"
	GroupByStage    GroupDimension = "stage"
	GroupByDispatch GroupDimension = "dispatch"
)

// untraced keys the rows no dispatch record names (transcript imports, standalone calls).
const untraced = "(untraced)"

// TraceLookup returns the trace of a dispatch; ok is false when no record names it.
type TraceLookup func(ids.DispatchID) (subagents.Trace, bool)

// ScopeOf is the limit scope a trace dimension counts over.
func ScopeOf(dim GroupDimension) meter.LimitScope {
	return meter.LimitScope(dim)
}

// RollupByTrace sums rows per run, order, stage or dispatch. A non-nil limit is read against every group (report only:
// the reading is attached as GroupRow.Limit and nothing is stopped).
func RollupByTrace(rows []meter.UsageRow, dim GroupDimension, lookup TraceLookup, limit *meter.Limit) []GroupRow {
	index := make(map[string]int)
	out := make([]GroupRow, 0)
	for _, row := range rows {
		key := traceKey(row, dim, lookup)
		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, GroupRow{Dimension: dim, Key: key})
		}
		g := &out[i]
		g.Usage = g.Usage.Add(row.Usage)
		g.Spend = g.Spend.Add(row.Spend)
		b, s := splitRollupSpend(meter.Rollup{Key: meter.RollupKey{Billing: row.Billing}, Spend: row.Spend})
		g.BilledMicros += b
		g.ShadowMicros += s
		if dim == GroupByDispatch && row.Try > 0 {
			g.addTry(row, b, s)
		}
	}
	for i := range out {
		if len(out[i].Tries) < 2 { // one try is the group itself
			out[i].Tries = nil
		}
		out[i].BilledUSD, out[i].ShadowUSD = out[i].BilledMicros.FormatUSD(), out[i].ShadowMicros.FormatUSD()
		if limit != nil {
			used := budget.Measured(limit.Budget, out[i].Usage, meter.Spend{USDMicros: out[i].BilledMicros})
			eval := limit.Eval(used, time.Time{}, time.Time{})
			out[i].Limit = &eval
		}
	}
	slices.SortFunc(out, func(a, b GroupRow) int {
		return cmp.Or(cmp.Compare(b.BilledMicros, a.BilledMicros), cmp.Compare(b.Usage.TotalTokens(), a.Usage.TotalTokens()),
			cmp.Compare(a.Key, b.Key))
	})
	return out
}

// addTry sums row into its try's share, keeping the tries in ascending order.
func (g *GroupRow) addTry(row meter.UsageRow, billed, shadow meter.MicroUSD) {
	i, found := slices.BinarySearchFunc(g.Tries, row.Try, func(t TryRow, n int) int { return cmp.Compare(t.Try, n) })
	if !found {
		g.Tries = slices.Insert(g.Tries, i, TryRow{Try: row.Try})
	}
	t := &g.Tries[i]
	t.Usage = t.Usage.Add(row.Usage)
	t.BilledMicros += billed
	t.ShadowMicros += shadow
}

func traceKey(row meter.UsageRow, dim GroupDimension, lookup TraceLookup) string {
	var trace subagents.Trace
	if lookup != nil {
		trace, _ = lookup(row.Dispatch)
	}
	var key string
	switch dim {
	case GroupByRun:
		key = string(cmp.Or(trace.Run, row.Run))
	case GroupByOrder:
		key = string(trace.Order)
	case GroupByStage:
		key = string(trace.Stage)
	default:
		key = string(row.Dispatch)
	}
	return cmp.Or(key, untraced)
}

// TraceReportSchemaVersion is the JSON schema version of TraceReport.
const TraceReportSchemaVersion = 1

// TraceReport is the structured result of usage --by (schema: 1).
type TraceReport struct {
	Schema  int            `json:"schema"`
	By      GroupDimension `json:"by"`
	Zone    string         `json:"zone"`
	Groups  []GroupRow     `json:"groups"`
	Refresh *Refresh       `json:"refresh,omitempty"`
}

// GroupsFor selects a rollup group dimension from CostReport and evaluates an optional report-only limit.
func (r CostReport) GroupsFor(dim GroupDimension, limit *meter.Limit) ([]GroupRow, bool) {
	var groups []GroupRow
	switch dim {
	case GroupByDay:
		groups = slices.Clone(r.ByDay)
	case GroupByAgent:
		groups = slices.Clone(r.ByAgent)
	case GroupByProvider:
		groups = slices.Clone(r.ByProvider)
	case GroupByProfile:
		groups = slices.Clone(r.ByProfile)
	case GroupByModel:
		groups = slices.Clone(r.ByModel)
	default:
		return nil, false
	}
	if limit != nil {
		for i := range groups {
			used := budget.Measured(limit.Budget, groups[i].Usage, meter.Spend{USDMicros: groups[i].BilledMicros})
			eval := limit.Eval(used, time.Time{}, time.Time{})
			groups[i].Limit = &eval
		}
	}
	return groups, true
}
