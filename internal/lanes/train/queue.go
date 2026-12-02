package train

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
)

var lastQueueNano atomic.Int64

func nextMonotonicNano() int64 {
	now := time.Now().UnixNano()
	for {
		prev := lastQueueNano.Load()
		next := max(now, prev+1)
		if lastQueueNano.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// Enqueue writes a distinct monotonic queue ref for laneName -> tipOID without blocking on any lock.
func Enqueue(ctx context.Context, rw *refs.Writer, mainDir, targetBranch, laneName, tipOID string) (QueueItem, error) {
	mainDir = strings.TrimSpace(mainDir)
	laneName = strings.TrimSpace(laneName)
	tipOID = strings.TrimSpace(tipOID)
	if mainDir == "" || laneName == "" || tipOID == "" {
		return QueueItem{}, errors.New("train: mainDir, laneName, and tipOID are required")
	}
	target := cmp.Or(strings.TrimPrefix(strings.TrimSpace(targetBranch), "refs/heads/"), "main")
	ts := nextMonotonicNano()
	qRef := refs.QueueRef(target, laneName, ts)
	var err error
	for range 2 { // a receipt another enqueue consumed fails the swap: read again once
		var replaced []refs.Update
		var receipt string
		if replaced, receipt, err = replacedTipUpdates(ctx, mainDir, laneName, tipOID); err != nil {
			break
		}
		ups := append([]refs.Update{{Op: refs.OpCreate, Ref: qRef, NewOID: tipOID}}, replaced...)
		if receipt != "" { // only a receipt that was read is cleared: one written meanwhile keeps its mapping data
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: refs.EjectedRef(laneName), OldOID: receipt})
		}
		if rw != nil {
			err = rw.Submit(ctx, ups...)
		} else {
			err = refs.UpdateDirect(ctx, mainDir, ups...)
		}
		if err == nil || receipt == "" {
			break
		}
	}
	if err != nil {
		return QueueItem{}, fmt.Errorf("train: enqueue %s: %w", laneName, err)
	}
	return QueueItem{Ref: qRef, Lane: laneName, TipOID: tipOID, QueuedAt: ts}, nil
}

// replacedTipUpdates maps a conflict-ejected tip to tipOID: children recorded that tip as their parent.
func replacedTipUpdates(ctx context.Context, mainDir, laneName, tipOID string) (ups []refs.Update, receipt string, err error) {
	g := gitx.New(mainDir)
	receipt, err = g.RevParse(ctx, refs.EjectedRef(laneName))
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", missingEjectionOr(ctx, mainDir, laneName, err)
	}
	if receipt == "" {
		return nil, "", nil
	}
	prev, err := readEjectionBlob(ctx, g, laneName, receipt)
	if err != nil {
		return nil, "", err
	}
	if !prev.Conflict || prev.TipOID == "" || prev.TipOID == tipOID {
		return nil, receipt, nil
	}
	return []refs.Update{{Op: refs.OpUpdate, Ref: refs.ReplacedTipRef(laneName, prev.TipOID), NewOID: tipOID}}, receipt, nil
}

// missingEjectionOr returns nil only when git confirms the receipt ref is absent (show-ref --exists exit 2).
func missingEjectionOr(ctx context.Context, mainDir, laneName string, revErr error) error {
	_, err := gitx.New(mainDir).Read(ctx, "show-ref", "--exists", refs.EjectedRef(laneName))
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 2 && ctx.Err() == nil {
		return nil
	}
	if err == nil {
		err = revErr
	}
	return fmt.Errorf("train: read ejection ref for %s: %w", laneName, err)
}

const maxLeaderReclaimRounds = 16

// EnqueueAndRun enqueues laneName and attempts a non-blocking leader election to drain the queue.
func EnqueueAndRun(ctx context.Context, cfg Config, laneName, tipOID string) (EnqueueResult, error) {
	norm, err := normalizeConfig(cfg)
	if err != nil {
		return EnqueueResult{}, err
	}
	if _, err := Enqueue(ctx, nil, norm.MainDir, norm.TargetBranch, laneName, tipOID); err != nil {
		return EnqueueResult{}, err
	}
	return electAndDrain(ctx, norm, true)
}

// Drain attempts a non-blocking leader election to drain already-queued lanes without enqueuing a new one.
func Drain(ctx context.Context, cfg Config) (EnqueueResult, error) {
	norm, err := normalizeConfig(cfg)
	if err != nil {
		return EnqueueResult{}, err
	}
	return electAndDrain(ctx, norm, false)
}

func electAndDrain(ctx context.Context, norm Config, queued bool) (EnqueueResult, error) {
	lockPath := leaderLockPath(norm.CommonGitDir, norm.TargetBranch)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return EnqueueResult{}, fmt.Errorf("train: create lock dir: %w", err)
	}
	res, err := tryElectAndDrain(ctx, norm, lockPath)
	res.Queued = queued
	return res, err
}

func tryElectAndDrain(ctx context.Context, norm Config, lockPath string) (EnqueueResult, error) {
	res := EnqueueResult{Queued: true}
	prefix := refs.QueuePrefixFor(norm.TargetBranch)
	for round := range maxLeaderReclaimRounds {
		ran, drained, runErr, lockErr := runLeaderRound(ctx, norm, lockPath, &res)
		if lockErr != nil {
			return res, lockErr
		}
		if !ran {
			setNonLeaderPID(&res, lockPath, round)
			return res, nil
		}
		if runErr != nil || !drained {
			return res, runErr
		}
		more, listErr := hasQueuedRefs(ctx, norm.MainDir, prefix)
		if listErr != nil || !more {
			return res, listErr
		}
	}
	return res, nil
}

func runLeaderRound(ctx context.Context, norm Config, lockPath string, res *EnqueueResult) (ran, drained bool, runErr, lockErr error) {
	ran, lockErr = paths.TryFileLock(lockPath, 0, func() error {
		res.BecameLeader = true
		res.LeaderPID = os.Getpid()
		_ = writeLeaderPID(lockPath, res.LeaderPID)
		var landed, ejected []Outcome
		landed, ejected, drained, runErr = drainQueueAsLeader(ctx, norm)
		res.Landed = append(res.Landed, landed...)
		res.Ejected = append(res.Ejected, ejected...)
		return nil
	})
	return ran, drained, runErr, lockErr
}

func setNonLeaderPID(res *EnqueueResult, lockPath string, round int) {
	if round == 0 {
		res.LeaderPID = readLeaderPID(lockPath)
	}
}

func hasQueuedRefs(ctx context.Context, mainDir, prefix string) (bool, error) {
	entries, err := refs.ListPrefix(ctx, mainDir, prefix)
	return len(entries) > 0, err
}

func drainQueueAsLeader(ctx context.Context, cfg Config) ([]Outcome, []Outcome, bool, error) {
	tr, err := New(cfg)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = tr.Close() }()
	var allLanded, allEjected []Outcome
	for range 64 {
		entries, err := refs.ListPrefix(ctx, cfg.MainDir, refs.QueuePrefixFor(cfg.TargetBranch))
		if err != nil {
			return allLanded, allEjected, false, err
		}
		if len(entries) == 0 {
			return allLanded, allEjected, true, nil
		}
		landed, ejected, err := tr.RunOnce(ctx)
		allLanded = append(allLanded, landed...)
		allEjected = append(allEjected, ejected...)
		if err != nil || (len(landed) == 0 && len(ejected) == 0) {
			return allLanded, allEjected, false, err
		}
	}
	return allLanded, allEjected, false, nil
}

func leaderLockPath(commonGitDir, targetBranch string) string {
	slug := refs.TargetSlug(targetBranch)
	return filepath.Join(commonGitDir, "lanes", "train-"+slug+".lock")
}

func writeLeaderPID(lockPath string, pid int) error {
	return paths.AtomicWriteNoSync(lockPath+".pid", []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

func readLeaderPID(lockPath string) int {
	raw, err := os.ReadFile(lockPath + ".pid")
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

// ListQueue returns every currently queued item for targetBranch (default: main).
func ListQueue(ctx context.Context, mainDir, targetBranch string) ([]QueueItem, error) {
	target := cmp.Or(strings.TrimPrefix(strings.TrimSpace(targetBranch), "refs/heads/"), "main")
	prefix := refs.QueuePrefixFor(target)
	entries, err := refs.ListPrefix(ctx, mainDir, prefix)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	items := make([]QueueItem, 0, len(entries))
	for _, e := range entries {
		ts, laneName := parseQueueRefSuffix(strings.TrimPrefix(e.Ref, prefix))
		items = append(items, QueueItem{Ref: e.Ref, Lane: laneName, TipOID: e.OID, QueuedAt: ts})
	}
	return items, nil
}

func (t *Train) snapshotQueue(ctx context.Context) ([]QueueItem, string, error) {
	items, err := ListQueue(ctx, t.cfg.MainDir, t.cfg.TargetBranch)
	if err != nil || len(items) == 0 {
		return nil, "", err
	}
	headOID, err := t.git.RevParse(ctx, targetBranchRef(t.cfg.TargetBranch)+"^{commit}")
	if err != nil {
		return nil, "", fmt.Errorf("train: resolve target %s: %w", t.cfg.TargetBranch, err)
	}
	return items, headOID, nil
}

type parentState struct {
	landedOID  string            // verified ancestor of target headOID (from /landed)
	landedTips []string          // pre-replay tips whose landed commit is in target headOID or current batch
	replaced   map[string]string // conflict-ejected tip -> resolved tip that replaced it (from /replaced-tips/)
	blocked    bool              // currently queued or ejected: blocks unversioned dependencies only
}

func markParentStacked(available map[string]parentState, laneName, landedOID, tipOID string) {
	slug := refs.TargetSlug(laneName)
	st := available[slug]
	st.landedOID, st.blocked = landedOID, false
	if tipOID != "" && !slices.Contains(st.landedTips, tipOID) {
		st.landedTips = append(st.landedTips, tipOID)
	}
	available[slug] = st
}

func (t *Train) queueWithParents(ctx context.Context, headOID string, items []QueueItem) ([]QueueItem, map[string]parentState, error) {
	entries, err := refs.ListPrefix(ctx, t.cfg.MainDir, refs.LanesPrefix)
	if err != nil {
		return nil, nil, err
	}
	byRef := make(map[string]string, len(entries))
	for _, e := range entries {
		byRef[e.Ref] = e.OID
	}
	items = slices.Clone(items)
	needed := make(map[string]bool)
	for i, it := range items {
		items[i].Parents, items[i].ParentTips = nil, nil
		oid := byRef[refs.ParentRef(it.Lane)]
		if oid == "" {
			continue
		}
		data, err := t.git.Read(ctx, "cat-file", "blob", oid)
		if err != nil {
			return nil, nil, fmt.Errorf("train: read parents for %s: %w", it.Lane, err)
		}
		parseParentBlob(string(data), &items[i])
		for _, p := range items[i].Parents {
			needed[p] = true
		}
	}
	available := make(map[string]parentState, len(needed)+len(items))
	if len(needed) > 0 {
		var err error
		if available, err = t.seedParentStates(ctx, headOID, entries, needed); err != nil {
			return nil, nil, err
		}
	}
	for _, it := range items {
		slug := refs.TargetSlug(it.Lane)
		st := available[slug]
		st.blocked = true
		available[slug] = st
	}
	return orderQueueParents(items), available, nil
}

func (t *Train) seedParentStates(ctx context.Context, headOID string, entries []refs.Entry, needed map[string]bool) (map[string]parentState, error) {
	available := make(map[string]parentState, len(needed))
	for _, e := range entries {
		if lane, ok := strings.CutSuffix(strings.TrimPrefix(e.Ref, refs.LanesPrefix), "/landed"); ok && needed[lane] {
			anc, err := t.git.IsAncestor(ctx, e.OID, headOID)
			if err != nil {
				return nil, fmt.Errorf("train: check landed ancestry for %s: %w", lane, err)
			}
			if anc {
				available[lane] = parentState{landedOID: e.OID}
			}
		}
	}
	for _, e := range entries {
		if err := t.seedLaneRef(ctx, headOID, e, needed, available); err != nil {
			return nil, err
		}
	}
	return available, nil
}

// seedLaneRef folds one landed-tips, ejected or replaced-tips receipt into its lane's parentState.
func (t *Train) seedLaneRef(ctx context.Context, headOID string, e refs.Entry, needed map[string]bool, available map[string]parentState) error {
	rest := strings.TrimPrefix(e.Ref, refs.LanesPrefix)
	if lane, tip, ok := strings.Cut(rest, "/landed-tips/"); ok && tip != "" && needed[lane] {
		anc, err := t.git.IsAncestor(ctx, e.OID, headOID)
		if err != nil {
			return fmt.Errorf("train: check landed-tip ancestry for %s: %w", lane, err)
		}
		if anc {
			st := available[lane]
			st.landedTips = append(st.landedTips, tip)
			available[lane] = st
		}
	} else if lane, ok := strings.CutSuffix(rest, "/ejected"); ok && needed[lane] {
		st := available[lane]
		st.blocked = true
		available[lane] = st
	} else if lane, tip, ok := strings.Cut(rest, "/replaced-tips/"); ok && tip != "" && needed[lane] {
		st := available[lane]
		if st.replaced == nil {
			st.replaced = make(map[string]string)
		}
		st.replaced[tip] = e.OID
		available[lane] = st
	}
	return nil
}

func parseParentBlob(raw string, it *QueueItem) {
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		slug := refs.TargetSlug(fields[0])
		it.Parents = append(it.Parents, slug)
		if len(fields) > 1 {
			if it.ParentTips == nil {
				it.ParentTips = make(map[string]string)
			}
			it.ParentTips[slug] = fields[1]
		}
	}
}

// Cycles stay queued: visiting breaks recursion, while parentsAvailable prevents premature stacking.
func orderQueueParents(items []QueueItem) []QueueItem {
	byLane := make(map[string]QueueItem, len(items))
	for _, it := range items {
		byLane[refs.TargetSlug(it.Lane)] = it
	}
	seen := make(map[string]bool, len(items))
	ordered := make([]QueueItem, 0, len(items))
	var visit func(QueueItem)
	visit = func(it QueueItem) {
		name := refs.TargetSlug(it.Lane)
		if seen[name] {
			return
		}
		seen[name] = true
		for _, parent := range it.Parents {
			if p, queued := byLane[parent]; queued {
				visit(p)
			}
		}
		ordered = append(ordered, it)
	}
	for _, it := range items {
		visit(it)
	}
	return ordered
}

func (t *Train) parentsAvailable(ctx context.Context, it QueueItem, available map[string]parentState) (bool, error) {
	for _, parent := range it.Parents {
		st, ok := available[parent]
		if !ok {
			return false, nil
		}
		wantTip := it.ParentTips[parent]
		if wantTip == "" {
			if st.blocked || (st.landedOID == "" && len(st.landedTips) == 0) {
				return false, nil
			}
			continue
		}
		ok, err := t.tipSatisfied(ctx, parent, it.Lane, wantTip, st)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func (t *Train) tipSatisfied(ctx context.Context, parent, child, wantTip string, st parentState) (bool, error) {
	cands := st.landedTips
	if len(cands) == 0 && st.landedOID != "" {
		cands = []string{st.landedOID} // legacy /landed receipt without /landed-tips/
	}
	// A conflict-resolved parent lands a cherry-picked tip; follow the replacement chain (bounded against cycles).
	for range len(st.replaced) + 1 {
		ok, err := t.tipLanded(ctx, parent, child, wantTip, cands)
		next := st.replaced[wantTip]
		if err != nil || ok || next == "" {
			return ok, err
		}
		wantTip = next
	}
	return false, nil
}

func (t *Train) tipLanded(ctx context.Context, parent, child, wantTip string, cands []string) (bool, error) {
	for _, have := range cands {
		if have == wantTip {
			return true, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, err := t.git.Read(ctx, "cat-file", "-e", have+"^{commit}"); err != nil {
			if isMissingCommitErr(err) {
				continue // historical tip pruned from object store; check remaining receipts
			}
			return false, fmt.Errorf("train: verify parent %s tip for %s: %w", parent, child, err)
		}
		anc, err := t.git.IsAncestor(ctx, wantTip, have)
		if err != nil {
			return false, fmt.Errorf("train: check parent %s tip for %s: %w", parent, child, err)
		}
		if anc {
			return true, nil
		}
	}
	return false, nil
}

func isMissingCommitErr(err error) bool {
	ee, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	if ee.ExitCode() == 1 {
		return true
	}
	msg := strings.ToLower(string(ee.Stderr))
	return strings.Contains(msg, "not a valid object") || strings.Contains(msg, "bad file")
}

func parseQueueRefSuffix(suffix string) (int64, string) {
	tsPart, lanePart, ok := strings.Cut(suffix, "-")
	if !ok {
		return 0, suffix
	}
	ts, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil {
		return 0, suffix
	}
	return ts, lanePart
}

func (t *Train) deleteQueueRefs(ctx context.Context, items ...QueueItem) error {
	if len(items) == 0 {
		return nil
	}
	ups := make([]refs.Update, 0, len(items))
	for _, it := range items {
		if it.Ref != "" {
			ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: it.Ref, OldOID: it.TipOID})
		}
	}
	if len(ups) == 0 {
		return nil
	}
	return t.rw.Submit(ctx, ups...)
}
