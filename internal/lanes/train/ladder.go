package train

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/lanes/gate"
	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/pool"
)

var errAncestorFailed = errors.New("train: ancestor rung failed")

func (t *Train) runStageB(ctx context.Context, headOID string, cands []stackedLane) ([]stackedLane, *Outcome, error) {
	if t.cfg.NoVerify {
		return cands, nil, nil
	}
	rungs := buildRungs(headOID, cands, t.pool.Size())
	results := t.executeRungsConcurrently(ctx, rungs)
	greenCount := 0
	for i := range rungs {
		if results[i].Passed {
			greenCount++
			continue
		}
		return t.handleFailedRung(ctx, cands, rungs, i, results[i])
	}
	return cands, nil, nil
}

func buildRungs(headOID string, cands []stackedLane, poolSize int) []Rung {
	k := len(cands)
	s := max(1, poolSize)
	groupSize := 1
	if k > s {
		groupSize = (k + s - 1) / s
	}
	var rungs []Rung
	prevOID := headOID
	for start := 0; start < k; start += groupSize {
		end := min(k, start+groupSize)
		chunk := cands[start:end]
		r := Rung{
			Index:       len(rungs),
			Lanes:       make([]QueueItem, len(chunk)),
			BaseOID:     prevOID,
			CommitOID:   chunk[len(chunk)-1].afterOID,
			PerLaneOIDs: make(map[string]string, len(chunk)),
		}
		for i, sl := range chunk {
			r.Lanes[i] = sl.item
			r.PerLaneOIDs[sl.item.Lane] = sl.afterOID
		}
		rungs = append(rungs, r)
		prevOID = r.CommitOID
	}
	return rungs
}

func (t *Train) executeRungsConcurrently(ctx context.Context, rungs []Rung) []gate.Result {
	n := len(rungs)
	results := make([]gate.Result, n)
	ctxs := make([]context.Context, n)
	cancels := make([]context.CancelCauseFunc, n)
	parent := ctx
	for i := range n {
		ctxs[i], cancels[i] = context.WithCancelCause(parent)
		parent = ctxs[i]
	}
	defer func() {
		for _, c := range cancels {
			c(nil)
		}
	}()
	cpuWeight := max(1, t.pool.CPUBudget()/max(1, n))
	contended := n > 1
	var wg sync.WaitGroup
	for i := range n {
		r := rungs[i]
		rCtx := ctxs[i]
		cancelSelf := cancels[i]
		wg.Go(func() {
			res := t.evalOneRung(rCtx, r, cpuWeight, contended)
			results[i] = res
			if !res.Passed {
				cancelSelf(errAncestorFailed)
			}
		})
	}
	wg.Wait()
	return results
}

func (t *Train) evalOneRung(ctx context.Context, r Rung, cpuWeight int, contended bool) gate.Result {
	slot, err := t.pool.Acquire(ctx, cpuWeight)
	if err != nil {
		return gate.Result{Err: err}
	}
	defer t.pool.Release(slot)
	if err := t.pool.Checkout(ctx, slot, r.CommitOID); err != nil {
		return gate.Result{Err: err}
	}
	sc, err := t.gate.Scope(ctx, slot.Dir, r.BaseOID, r.CommitOID)
	if err != nil {
		return gate.Result{Err: err}
	}
	r.Scope = sc
	runner := t.runner
	if runner == nil {
		runner = t.defaultRungRunner
	}
	return runner(ctx, slot, r, contended)
}

func (t *Train) defaultRungRunner(ctx context.Context, slot *pool.Slot, r Rung, contended bool) gate.Result {
	if hookRes := t.runPreMergeHooks(ctx, slot.Dir, r); hookRes != nil {
		return *hookRes
	}
	return t.gate.Run(ctx, slot, gate.RunOptions{
		BaseOID:   r.BaseOID,
		CommitOID: r.CommitOID,
		Scope:     r.Scope.Packages,
		Full:      r.Scope.Full,
		AllowSlow: t.cfg.AllowSlowTests,
		Contended: contended,
		CustomCmd: t.cfg.CustomGate,
	})
}

func (t *Train) runPreMergeHooks(ctx context.Context, slotDir string, r Rung) *gate.Result {
	for _, it := range r.Lanes {
		env := hook.Env{
			Name:   it.Lane,
			Path:   filepath.Join(t.cfg.LanesRoot, it.Lane),
			Base:   it.BaseOID,
			Target: t.cfg.TargetBranch,
			Commit: r.PerLaneOIDs[it.Lane],
			Root:   t.cfg.MainDir,
		}
		res := hook.Run(ctx, slotDir, t.cfg.MainDir, t.cfg.CommonGitDir, hook.PreMerge, env, t.cfg.Out)
		if res.Ran && res.Err != nil {
			return &gate.Result{
				Passed: false,
				Output: res.Output,
				Err:    fmt.Errorf("pre-merge hook failed for %s: %w", it.Lane, res.Err),
			}
		}
	}
	return nil
}

func (t *Train) handleFailedRung(ctx context.Context, cands []stackedLane, rungs []Rung, failIdx int, failRes gate.Result) ([]stackedLane, *Outcome, error) {
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	prefixCount := 0
	for i := range failIdx {
		prefixCount += len(rungs[i].Lanes)
	}
	failedGroup := cands[prefixCount : prefixCount+len(rungs[failIdx].Lanes)]
	extraGreen, badLane, badRes := t.bisectGroup(ctx, rungs[failIdx].BaseOID, failedGroup, failRes)
	green := cands[:prefixCount+len(extraGreen)]
	_ = t.deleteQueueRefs(ctx, badLane.item)
	reason := formatGateFailureReason(badRes)
	out := &Outcome{
		Lane:       badLane.item.Lane,
		BeforeOID:  badLane.beforeOID,
		Reason:     reason,
		GateFailed: true,
		Err:        badRes.Err,
	}
	return green, out, nil
}

func (t *Train) bisectGroup(ctx context.Context, baseOID string, group []stackedLane, lastRes gate.Result) ([]stackedLane, stackedLane, gate.Result) {
	var green []stackedLane
	curBase := baseOID
	curGroup := group
	curRes := lastRes
	for len(curGroup) > 1 {
		mid := len(curGroup) / 2
		left := curGroup[:mid]
		leftRung := buildSingleRung(curBase, left)
		res := t.evalOneRung(ctx, leftRung, t.pool.CPUBudget(), false)
		if res.Passed {
			green = append(green, left...)
			curBase = left[len(left)-1].afterOID
			curGroup = curGroup[mid:]
		} else {
			curGroup = left
			curRes = res
		}
	}
	return green, curGroup[0], curRes
}

func buildSingleRung(baseOID string, group []stackedLane) Rung {
	r := Rung{
		Lanes:       make([]QueueItem, len(group)),
		BaseOID:     baseOID,
		CommitOID:   group[len(group)-1].afterOID,
		PerLaneOIDs: make(map[string]string, len(group)),
	}
	for i, sl := range group {
		r.Lanes[i] = sl.item
		r.PerLaneOIDs[sl.item.Lane] = sl.afterOID
	}
	return r
}

func formatGateFailureReason(res gate.Result) string {
	var failedPkgs []string
	for _, pt := range res.Timings {
		if pt.Failed {
			failedPkgs = append(failedPkgs, pt.Package)
		}
	}
	msg := "gate failed"
	if len(failedPkgs) > 0 {
		msg = "gate failed in " + strings.Join(failedPkgs, ", ")
	} else if res.Err != nil {
		msg = res.Err.Error()
	}
	if out := strings.TrimSpace(res.Output); out != "" {
		return cmp.Or(msg, "gate failed") + ": " + out
	}
	return msg
}
