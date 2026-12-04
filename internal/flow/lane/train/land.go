package train

import (
	"context"
	"errors"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
)

// record writes refs/lanes/<lane>/{landed,ejected} plus the JSONL ledger (never Markdown), then dequeues.
func (t *train) record(ctx context.Context, base string, out outcome) error {
	var failures error
	for _, it := range out.landed {
		receipt := t.receipt(it, base)
		receipt.AfterOID, receipt.Result = out.tip, status.LandLanded
		failures = errors.Join(failures, t.finish(ctx, it, receipt))
		t.result.Landed = append(t.result.Landed, receipt)
	}
	for _, ejected := range out.ejected {
		receipt := t.receipt(ejected.item, base)
		receipt.Result, receipt.Reason, receipt.Detail = status.LandEjected, ejected.reason, ejected.detail
		failures = errors.Join(failures, t.finish(ctx, ejected.item, receipt))
		t.result.Ejected = append(t.result.Ejected, receipt)
	}
	return failures
}

func (t *train) receipt(it item, base string) subagents.LandReceipt {
	return subagents.LandReceipt{Schema: 1, Trace: subagents.Trace{Lane: it.lane}, Ref: it.entry.Ref,
		Lane: it.lane, TipOID: it.entry.TipOID, BeforeOID: base, At: now()}
}

// finish dequeues only after the receipt is durable, so a crash leaves the item queued rather than lost.
func (t *train) finish(ctx context.Context, it item, receipt subagents.LandReceipt) error {
	if err := refs.RecordReceipt(ctx, t.opts.Repo, t.opts.StateDir, receipt); err != nil {
		return err
	}
	return refs.Dequeue(ctx, t.opts.Repo, it.entry.Ref, it.entry.TipOID)
}
