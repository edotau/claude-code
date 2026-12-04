package train

import (
	"context"
	"errors"
	"fmt"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gate"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/pool"
)

// ErrTargetBroken means the target tip itself fails the gate, so no lane is ejected for the failure.
var ErrTargetBroken = errors.New("merge train target fails its own gate")

// ejection is one lane that will not land this round and why.
type ejection struct {
	item   item
	reason subagents.EjectReason
	detail string
}

// outcome is a settled batch: tip is the highest passing rung, every item is either landed or ejected.
type outcome struct {
	tip     string
	landed  []item
	ejected []ejection
}

// settle gates the ladder, else bisects: each half settles on the prior passing tip; root is the round's start.
func (t *train) settle(ctx context.Context, root, base string, items []item) (outcome, error) {
	tip, clean, ejected, err := t.stack(ctx, base, items)
	out := outcome{tip: base, ejected: ejected}
	if err != nil || len(clean) == 0 {
		return out, err
	}
	verdict, err := t.verify(ctx, tip)
	if err != nil {
		return out, err
	}
	if verdict.Passed {
		out.tip, out.landed = tip, clean
		return out, nil
	}
	if len(clean) == 1 {
		return t.blame(ctx, root, out, clean[0], verdict)
	}
	mid := len(clean) / 2
	left, err := t.settle(ctx, root, base, clean[:mid])
	if err != nil {
		return out, err
	}
	right, err := t.settle(ctx, root, left.tip, clean[mid:])
	if err != nil {
		return out, err
	}
	out.tip = right.tip
	out.landed = append(left.landed, right.landed...)
	out.ejected = append(append(out.ejected, left.ejected...), right.ejected...)
	return out, nil
}

// blame ejects a lone failing lane, but only after confirming the round's starting tip passes the same gate.
func (t *train) blame(ctx context.Context, root string, out outcome, it item, verdict gate.Result) (outcome, error) {
	healthy, err := t.verify(ctx, root)
	if err != nil {
		return out, err
	}
	if !healthy.Passed {
		return out, fmt.Errorf("%w: %s at %s: %s", ErrTargetBroken, t.opts.Target, root, tail(healthy.Output))
	}
	detail := fmt.Sprintf("exit %d: %s", verdict.ExitCode, tail(verdict.Output))
	out.ejected = append(out.ejected, ejection{item: it, reason: subagents.EjectGateFailed, detail: detail})
	return out, nil
}

// verify gates commit in the leased scratch worktree; verdicts are keyed by tree, so equal content is gated once.
func (t *train) verify(ctx context.Context, commit string) (gate.Result, error) {
	tree, err := gitx.RevParse(ctx, t.opts.Repo, commit+"^{tree}")
	if err != nil {
		return gate.Result{}, err
	}
	if verdict, ok := t.verdicts[tree]; ok {
		return verdict, nil
	}
	scratch, err := t.scratch(ctx, commit)
	if err != nil {
		return gate.Result{}, err
	}
	if err := gitx.CheckoutDetached(ctx, scratch, commit); err != nil {
		return gate.Result{}, err
	}
	var command []string
	if t.opts.Gate != "" {
		command = []string{t.opts.Gate}
	}
	verdict, err := gate.Run(ctx, scratch, command...)
	if err != nil {
		return verdict, fmt.Errorf("gate %s: %w", commit, err)
	}
	t.verdicts[tree] = verdict
	return verdict, nil
}

// scratch leases one detached pool worktree for the whole run; a busy pool is returned, never waited on.
func (t *train) scratch(ctx context.Context, commit string) (string, error) {
	if t.lease != nil {
		return t.lease.Path, nil
	}
	if t.pool == nil {
		manager, err := pool.New(t.opts.Repo, t.opts.Pool)
		if err != nil {
			return "", err
		}
		t.pool = manager
	}
	lease, err := t.pool.TryAcquire(ctx, commit, 1)
	if err != nil {
		return "", fmt.Errorf("scratch worktree: %w", err)
	}
	t.lease = lease
	return lease.Path, nil
}
