package price

import (
	"context"

	"github.com/edotau/claude-code/internal/core/meter"
)

// Sink persists one usage row; *ledger.Store satisfies it.
type Sink interface {
	AppendAndIndex(ctx context.Context, row meter.UsageRow) error
}

// Settler stamps a proxy row's cost once, at settlement, from the table's list price (D12).
// Charged cost appears only under api billing; subscription and free rows carry the list price as shadow (D18).
// A row it cannot price is written as is, so a missing price never stops a call.
type Settler struct {
	Next  Sink
	Table *Table
}

// AppendAndIndex prices the row and forwards it to the wrapped sink.
func (s Settler) AppendAndIndex(ctx context.Context, row meter.UsageRow) error {
	if s.Table != nil && row.Spend.PriceRef == "" && row.Model != "" {
		row.Spend = s.Table.ComputeSpend(row.Provider, row.Model, row.Billing, row.Usage, row.Timestamp)
	}
	return s.Next.AppendAndIndex(ctx, row)
}
