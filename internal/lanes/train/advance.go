package train

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gate"
	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/live"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
)

const maxTargetMovedRetries = 3

func (t *Train) runStageC(ctx context.Context, headOID string, green []stackedLane) ([]Outcome, []Outcome, error) {
	targetCommit := green[len(green)-1].afterOID
	moved, err := t.advanceTarget(ctx, headOID, targetCommit, green)
	if err == nil && !moved {
		t.postAdvanceCleanup(green)
		return buildLandedOutcomes(green), nil, nil
	}
	if !moved {
		return nil, nil, err
	}
	return t.retryAfterTargetMoved(ctx, headOID, green)
}

func (t *Train) advanceTarget(ctx context.Context, headOID, targetCommit string, green []stackedLane) (bool, error) {
	wtPath, found, err := live.FindCheckout(ctx, t.git, t.cfg.TargetBranch)
	if err != nil {
		return false, err
	}
	if found {
		if _, err := live.Advance(ctx, wtPath, headOID, targetCommit); err != nil {
			return isTargetMovedErr(err), err
		}
		ups := buildReceiptAndQueueUpdates(green)
		if err := t.rw.Submit(ctx, ups...); err != nil {
			t.warnf("train: target advanced to %s but ref cleanup failed: %v\n", targetCommit, err)
		}
		return false, nil
	}
	ref := targetBranchRef(t.cfg.TargetBranch)
	ups := make([]refs.Update, 0, 1+3*len(green))
	ups = append(ups, refs.Update{Op: refs.OpUpdate, Ref: ref, OldOID: headOID, NewOID: targetCommit})
	ups = append(ups, buildReceiptAndQueueUpdates(green)...)
	if err := t.rw.Submit(ctx, ups...); err != nil {
		return isCASRefFailure(err, ref), err
	}
	return false, nil
}

func buildReceiptAndQueueUpdates(green []stackedLane) []refs.Update {
	ups := make([]refs.Update, 0, 4*len(green))
	for _, sl := range green {
		if sl.item.Ref != "" {
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: sl.item.Ref, OldOID: sl.item.TipOID})
		}
		ups = append(ups,
			refs.Update{Op: refs.OpUpdate, Ref: refs.LandedRef(sl.item.Lane), NewOID: sl.afterOID},
			refs.Update{Op: refs.OpDelete, Ref: refs.EjectedRef(sl.item.Lane)},
		)
		if sl.item.TipOID != "" {
			ups = append(ups, refs.Update{Op: refs.OpUpdate, Ref: refs.LandedTipRef(sl.item.Lane), NewOID: sl.item.TipOID})
		}
	}
	return ups
}

func (t *Train) recordAlreadyLanded(ctx context.Context, headOID string, it QueueItem) (Outcome, string, error) {
	tip := t.preservedLandedTip(ctx, headOID, it)
	updates := buildReceiptAndQueueUpdates([]stackedLane{{item: it, afterOID: headOID}})
	for i := range updates {
		if updates[i].Ref == refs.LandedTipRef(it.Lane) {
			updates[i].NewOID = tip // keep original queued TipOID on the queue-ref delete CAS
		}
	}
	out := Outcome{
		Lane: it.Lane, TipOID: it.TipOID, BeforeOID: headOID, AfterOID: headOID, Reason: "already landed", Landed: true,
	}
	return out, tip, t.rw.Submit(ctx, updates...)
}

func (t *Train) preservedLandedTip(ctx context.Context, headOID string, it QueueItem) string {
	prevTip, err := t.git.RevParse(ctx, refs.LandedTipRef(it.Lane))
	if err != nil || prevTip == "" || prevTip == it.TipOID {
		return it.TipOID
	}
	prevLanded, err := t.git.RevParse(ctx, refs.LandedRef(it.Lane))
	if err != nil || prevLanded == "" {
		return it.TipOID
	}
	inHead, err := t.git.IsAncestor(ctx, prevLanded, headOID)
	if err != nil || !inHead {
		return it.TipOID
	}
	if anc, aerr := t.git.IsAncestor(ctx, it.TipOID, prevTip); aerr == nil && anc {
		return prevTip
	}
	return it.TipOID
}

func isTargetMovedErr(err error) bool {
	return errors.Is(err, live.ErrTargetMoved) || errors.Is(err, live.ErrNotFastForward)
}

func isCASRefFailure(err error, targetRef string) bool {
	if err == nil {
		return false
	}
	if be, ok := errors.AsType[*refs.BatchError](err); ok {
		for _, f := range be.Failures {
			if f.Update.Ref == targetRef {
				return true
			}
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "cannot lock ref") || strings.Contains(msg, "but expected")
}

type movedRetryStep struct {
	newHeadOID string
	replayed   []stackedLane
	landed     []Outcome
	ejected    []Outcome
	retry      bool
}

func (t *Train) retryAfterTargetMoved(ctx context.Context, oldHeadOID string, green []stackedLane) ([]Outcome, []Outcome, error) {
	var landed, ejected []Outcome
	curOldHead := oldHeadOID
	curGreen := green
	for range maxTargetMovedRetries {
		step, err := t.retryTargetMovedOnce(ctx, curOldHead, curGreen)
		landed = append(landed, step.landed...)
		ejected = append(ejected, step.ejected...)
		if err != nil || !step.retry {
			return landed, ejected, err
		}
		curOldHead = step.newHeadOID
		curGreen = step.replayed
	}
	return landed, ejected, nil
}

func (t *Train) retryTargetMovedOnce(ctx context.Context, oldHeadOID string, green []stackedLane) (movedRetryStep, error) {
	var step movedRetryStep
	newHeadOID, err := t.git.RevParse(ctx, targetBranchRef(t.cfg.TargetBranch)+"^{commit}")
	if err != nil {
		return step, fmt.Errorf("train: resolve moved target head: %w", err)
	}
	step.newHeadOID = newHeadOID
	replayed, already, rej, err := t.restackGreenPrefix(ctx, newHeadOID, green)
	step.landed, step.ejected, step.replayed = already, rej, replayed
	if err != nil || len(replayed) == 0 {
		return step, err
	}
	if ok, err := t.verifyRestacked(ctx, oldHeadOID, newHeadOID, replayed, &step.ejected); err != nil || !ok {
		return step, err
	}
	finalCommit := replayed[len(replayed)-1].afterOID
	moved, err := t.advanceTarget(ctx, newHeadOID, finalCommit, replayed)
	if moved {
		step.retry = true
		return step, nil
	}
	if err != nil {
		return step, err
	}
	t.postAdvanceCleanup(replayed)
	step.landed = append(step.landed, buildLandedOutcomes(replayed)...)
	return step, nil
}

func (t *Train) verifyRestacked(ctx context.Context, oldHeadOID, newHeadOID string, replayed []stackedLane, ejected *[]Outcome) (bool, error) {
	if t.cfg.NoVerify {
		return true, nil
	}
	ok, badOut, err := t.reverifyDeltaScope(ctx, oldHeadOID, newHeadOID, replayed)
	if badOut != nil {
		*ejected = append(*ejected, *badOut)
	}
	return ok, err
}

func (t *Train) restackGreenPrefix(ctx context.Context, newHeadOID string, green []stackedLane) ([]stackedLane, []Outcome, []Outcome, error) {
	items := make([]QueueItem, len(green))
	for i, sl := range green {
		items[i] = sl.item
	}
	items, available, err := t.queueWithParents(ctx, newHeadOID, items)
	if err != nil {
		return nil, nil, nil, err
	}
	var replayed []stackedLane
	var landed, ejected []Outcome
	cur := newHeadOID
	for _, it := range items {
		if ctx.Err() != nil {
			return replayed, landed, ejected, ctx.Err()
		}
		ok, err := t.parentsAvailable(ctx, it, available)
		if err != nil {
			return replayed, landed, ejected, err
		}
		if !ok {
			continue
		}
		if t.isAlreadyLanded(ctx, newHeadOID, it) {
			out, tip, err := t.recordAlreadyLanded(ctx, newHeadOID, it)
			if err != nil {
				return replayed, landed, ejected, err
			}
			landed = append(landed, out)
			available[refs.TargetSlug(it.Lane)] = parentState{landedOID: newHeadOID, tipOID: tip}
			continue
		}
		nextOID, out := t.stackOneCandidate(ctx, cur, it)
		if ctx.Err() != nil {
			return replayed, landed, ejected, ctx.Err()
		}
		if out != nil {
			ej, err := t.ejectQueued(ctx, it, *out)
			if err != nil {
				return replayed, landed, ejected, err
			}
			ejected = append(ejected, ej)
			continue
		}
		replayed = append(replayed, stackedLane{item: it, beforeOID: cur, afterOID: nextOID})
		available[refs.TargetSlug(it.Lane)] = parentState{landedOID: nextOID, tipOID: it.TipOID}
		cur = nextOID
	}
	return replayed, landed, ejected, nil
}

func (t *Train) reverifyDeltaScope(ctx context.Context, oldHeadOID, newHeadOID string, replayed []stackedLane) (bool, *Outcome, error) {
	finalCommit := replayed[len(replayed)-1].afterOID
	slot, err := t.pool.Acquire(ctx, t.pool.CPUBudget())
	if err != nil {
		return false, nil, err
	}
	defer t.pool.Release(slot)
	if err := t.pool.Checkout(ctx, slot, finalCommit); err != nil {
		return false, nil, err
	}
	sc, err := t.computeDeltaUnionScope(ctx, slot.Dir, oldHeadOID, newHeadOID, finalCommit)
	if err != nil {
		return false, nil, err
	}
	r := buildSingleRung(newHeadOID, replayed)
	r.Scope = sc
	runner := t.runner
	if runner == nil {
		runner = t.defaultRungRunner
	}
	res := runner(ctx, slot, r, false)
	if ctx.Err() != nil {
		return false, nil, ctx.Err()
	}
	if res.Passed {
		return true, nil, nil
	}
	if len(replayed) > 1 {
		return false, nil, nil
	}
	only := replayed[0]
	out, err := t.ejectQueued(ctx, only.item, Outcome{
		Lane:       only.item.Lane,
		BeforeOID:  only.beforeOID,
		Reason:     formatGateFailureReason(res),
		GateFailed: true,
		Err:        res.Err,
	})
	if err != nil {
		return false, nil, err
	}
	return false, &out, nil
}

func (t *Train) computeDeltaUnionScope(ctx context.Context, slotDir, oldHeadOID, newHeadOID, finalCommit string) (gate.ScopeResult, error) {
	if !t.shouldScopeGo(slotDir) {
		return gate.ScopeResult{}, nil
	}
	scDelta, err := t.gate.Scope(ctx, slotDir, oldHeadOID, newHeadOID)
	if err != nil || scDelta.Full {
		return scDelta, err
	}
	scReplayed, err := t.gate.Scope(ctx, slotDir, newHeadOID, finalCommit)
	if err != nil {
		return gate.ScopeResult{}, err
	}
	return unionScope(scDelta, scReplayed), nil
}

func unionScope(a, b gate.ScopeResult) gate.ScopeResult {
	if a.Full || b.Full {
		reason := a.Reason
		if !a.Full {
			reason = b.Reason
		}
		return gate.ScopeResult{Full: true, Reason: reason}
	}
	merged := make([]string, 0, len(a.Packages)+len(b.Packages))
	for _, p := range slices.Concat(a.Packages, b.Packages) {
		if !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	slices.Sort(merged)
	return gate.ScopeResult{Packages: merged, Reason: "scoped"}
}

func (t *Train) warnf(format string, args ...any) {
	w := t.out
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, format, args...)
}

func (t *Train) postAdvanceCleanup(landed []stackedLane) {
	names := make([]string, 0, len(landed))
	for _, sl := range landed {
		names = append(names, sl.item.Lane)
		env := hook.Env{
			Name:   sl.item.Lane,
			Path:   filepath.Join(t.cfg.LanesRoot, sl.item.Lane),
			Base:   sl.item.BaseOID,
			Target: t.cfg.TargetBranch,
			Commit: sl.afterOID,
			Root:   t.cfg.MainDir,
		}
		_, _ = hook.RunAsync(t.cfg.MainDir, t.cfg.MainDir, t.cfg.CommonGitDir, hook.PostMerge, env, "")
	}
	if !t.cfg.NoClean && t.sweeper != nil && len(names) > 0 {
		t.sweeper.Enqueue(sweep.SweepOptions{OnlyNames: names})
	}
}

func buildLandedOutcomes(landed []stackedLane) []Outcome {
	out := make([]Outcome, len(landed))
	for i, sl := range landed {
		out[i] = Outcome{
			Lane:      sl.item.Lane,
			TipOID:    sl.item.TipOID,
			BeforeOID: sl.beforeOID,
			AfterOID:  sl.afterOID,
			Reason:    "landed",
			Landed:    true,
		}
	}
	return out
}
