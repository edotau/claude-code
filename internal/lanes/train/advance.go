package train

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/live"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
)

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
		return false, t.rw.Submit(ctx, ups...)
	}
	ref := targetBranchRef(t.cfg.TargetBranch)
	ups := make([]refs.Update, 0, 1+2*len(green))
	ups = append(ups, refs.Update{Op: refs.OpUpdate, Ref: ref, OldOID: headOID, NewOID: targetCommit})
	ups = append(ups, buildReceiptAndQueueUpdates(green)...)
	if err := t.rw.Submit(ctx, ups...); err != nil {
		return isCASRefFailure(err, ref), err
	}
	return false, nil
}

func buildReceiptAndQueueUpdates(green []stackedLane) []refs.Update {
	ups := make([]refs.Update, 0, 2*len(green))
	for _, sl := range green {
		if sl.item.Ref != "" {
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: sl.item.Ref, OldOID: sl.item.TipOID})
		}
		ups = append(ups, refs.Update{Op: refs.OpUpdate, Ref: refs.LandedRef(sl.item.Lane), NewOID: sl.afterOID})
	}
	return ups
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

func (t *Train) retryAfterTargetMoved(ctx context.Context, oldHeadOID string, green []stackedLane) ([]Outcome, []Outcome, error) {
	newHeadOID, err := t.git.RevParse(ctx, targetBranchRef(t.cfg.TargetBranch)+"^{commit}")
	if err != nil {
		return nil, nil, fmt.Errorf("train: resolve moved target head: %w", err)
	}
	replayed, ejected := t.restackGreenPrefix(ctx, newHeadOID, green)
	if len(replayed) == 0 {
		return nil, ejected, nil
	}
	if !t.cfg.NoVerify {
		badOut, err := t.reverifyDeltaScope(ctx, oldHeadOID, newHeadOID, replayed)
		if err != nil || badOut != nil {
			if badOut != nil {
				ejected = append(ejected, *badOut)
			}
			return nil, ejected, err
		}
	}
	finalCommit := replayed[len(replayed)-1].afterOID
	if _, err := t.advanceTarget(ctx, newHeadOID, finalCommit, replayed); err != nil {
		return nil, ejected, err
	}
	t.postAdvanceCleanup(replayed)
	return buildLandedOutcomes(replayed), ejected, nil
}

func (t *Train) restackGreenPrefix(ctx context.Context, newHeadOID string, green []stackedLane) ([]stackedLane, []Outcome) {
	var replayed []stackedLane
	var ejected []Outcome
	cur := newHeadOID
	for _, sl := range green {
		nextOID, out := t.stackOneCandidate(ctx, newHeadOID, cur, sl.item)
		if out != nil {
			_ = t.deleteQueueRefs(ctx, sl.item)
			ejected = append(ejected, *out)
			continue
		}
		replayed = append(replayed, stackedLane{item: sl.item, beforeOID: cur, afterOID: nextOID})
		cur = nextOID
	}
	return replayed, ejected
}

func (t *Train) reverifyDeltaScope(ctx context.Context, oldHeadOID, newHeadOID string, replayed []stackedLane) (*Outcome, error) {
	finalCommit := replayed[len(replayed)-1].afterOID
	slot, err := t.pool.Acquire(ctx, t.pool.CPUBudget())
	if err != nil {
		return nil, err
	}
	defer t.pool.Release(slot)
	if err := t.pool.Checkout(ctx, slot, finalCommit); err != nil {
		return nil, err
	}
	sc, err := t.gate.Scope(ctx, slot.Dir, oldHeadOID, newHeadOID)
	if err != nil {
		return nil, err
	}
	r := buildSingleRung(newHeadOID, replayed)
	r.Scope = sc
	runner := t.runner
	if runner == nil {
		runner = t.defaultRungRunner
	}
	res := runner(ctx, slot, r, false)
	if res.Passed {
		return nil, nil
	}
	last := replayed[len(replayed)-1]
	_ = t.deleteQueueRefs(ctx, last.item)
	return &Outcome{
		Lane:       last.item.Lane,
		BeforeOID:  last.beforeOID,
		Reason:     formatGateFailureReason(res),
		GateFailed: true,
		Err:        res.Err,
	}, nil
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
			BeforeOID: sl.beforeOID,
			AfterOID:  sl.afterOID,
			Reason:    "landed",
			Landed:    true,
		}
	}
	return out
}
