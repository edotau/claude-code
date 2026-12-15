package lane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// maxRounds bounds one RunTrain; each round lands or ejects at least one item unless the target moved externally.
const maxRounds = 64

// TrainOptions configures one train run. Empty Target is main; empty Gate is go build ./... && go vet ./....
type TrainOptions struct {
	Repo     string      // any checkout of the target repository
	Target   string      // short branch name the queue lands on
	StateDir string      // root of lanes/<repo>/landed-YYYYMM.jsonl; empty means paths.StateDir()
	Gate     string      // optional trusted shell command replacing build and vet
	Batch    int         // most queue items stacked per round; defaults to 8
	Pool     PoolOptions // scratch verification worktree pool
}

// TrainResult reports one run. Holder is set, and Leader false, when a live leader already owns the train.
type TrainResult struct {
	Schema   int                     `json:"schema"`
	Leader   bool                    `json:"leader"`
	Holder   *Holder                 `json:"holder,omitempty"`
	Before   string                  `json:"before,omitempty"`
	After    string                  `json:"after,omitempty"`
	Landed   []subagents.LandReceipt `json:"landed,omitempty"`
	Ejected  []subagents.LandReceipt `json:"ejected,omitempty"`
	Waiting  []ids.QueueRef          `json:"waiting,omitempty"` // queued behind an unlanded parent or a duplicate
	Warnings []string                `json:"warnings,omitempty"`
	Review   *Presented              `json:"review,omitempty"` // where the landed work can be reviewed
}

// trainItem is one queued lane tip taken into a batch.
type trainItem struct {
	entry gitx.QueueEntry
	lane  ids.LaneName
	trace subagents.Trace
}

// train is the state of one leader's run; verdicts are memoized by tree so bisection never re-gates content.
type train struct {
	opts     TrainOptions
	leader   *Leader
	pool     *Pool
	lease    *PoolLease
	verdicts map[string]GateResult
	result   TrainResult
}

// RunTrain lands the target's queue if no live leader holds the train, and returns at once if one does.
func RunTrain(ctx context.Context, opts TrainOptions) (result TrainResult, err error) {
	if opts.Target == "" {
		opts.Target = "main"
	}
	if opts.Batch <= 0 {
		opts.Batch = 8
	}
	leader, holder, err := AcquireLeader(ctx, opts.Repo, opts.Target)
	if errors.Is(err, ErrLeaderBusy) {
		return TrainResult{Schema: 1, Holder: holder}, nil
	}
	if err != nil {
		return TrainResult{Schema: 1}, err
	}
	t := &train{opts: opts, leader: leader, verdicts: make(map[string]GateResult), result: TrainResult{Schema: 1, Leader: true}}
	defer func() {
		result = t.result
		err = errors.Join(err, t.close(context.WithoutCancel(ctx)))
	}()
	for range maxRounds {
		progressed, err := t.round(ctx)
		if err != nil || !progressed {
			return t.result, err
		}
	}
	t.warn(fmt.Sprintf("stopped after %d rounds; remaining items stay queued", maxRounds))
	return t.result, nil
}

func (t *train) close(ctx context.Context) error {
	var err error
	if t.lease != nil {
		err = t.lease.Release(ctx)
	}
	return errors.Join(err, t.leader.Release(ctx))
}

// round stacks one batch on the current target tip, settles it and fast-forwards the target by CAS.
func (t *train) round(ctx context.Context) (bool, error) {
	if err := t.leader.Renew(ctx); err != nil {
		return false, err
	}
	base, err := gitx.RevParse(ctx, t.opts.Repo, t.targetRef()+"^{commit}")
	if err != nil {
		return false, err
	}
	if t.result.Before == "" {
		t.result.Before = base
	}
	batch, err := t.pick(ctx)
	if err != nil || len(batch) == 0 {
		return false, err
	}
	out, err := t.settle(ctx, base, base, batch)
	if err != nil {
		return false, err
	}
	if out.tip != base {
		moved, err := t.advance(ctx, base, out.tip)
		if err != nil || !moved {
			return true, err
		}
	}
	t.result.After = out.tip
	return true, t.record(context.WithoutCancel(ctx), base, out)
}

// advance moves the target from base to tip by CAS; false means a human commit moved it and the round restacks.
func (t *train) advance(ctx context.Context, base, tip string) (bool, error) {
	if err := t.leader.Renew(ctx); err != nil {
		return false, err
	}
	err := gitx.CAS(ctx, t.opts.Repo, t.targetRef(), tip, base)
	if errors.Is(err, gitx.ErrConflict) {
		t.warn("target moved during verification; restacking on the new tip")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t.syncCheckout(context.WithoutCancel(ctx), base, tip)
	return true, nil
}

// pick takes queue items oldest first, deferring duplicates of a lane and lanes whose parents have not landed.
func (t *train) pick(ctx context.Context) ([]trainItem, error) {
	queue, err := gitx.ListQueue(ctx, t.opts.Repo, t.opts.Target)
	if err != nil {
		return nil, err
	}
	seen := make(map[ids.LaneName]bool)
	var batch []trainItem
	t.result.Waiting = nil
	for _, entry := range queue {
		lane := entry.Ref.Lane()
		ready, err := t.parentsLanded(ctx, lane)
		if err != nil {
			return nil, err
		}
		if seen[lane] || !ready || len(batch) >= t.opts.Batch {
			t.result.Waiting = append(t.result.Waiting, entry.Ref)
			continue
		}
		seen[lane] = true
		record, _, _, _ := Load(ctx, t.opts.Repo, lane)
		batch = append(batch, trainItem{entry: entry, lane: lane, trace: record.Trace})
	}
	return batch, nil
}

func (t *train) parentsLanded(ctx context.Context, lane ids.LaneName) (bool, error) {
	parents, _, err := gitx.ReadParents(ctx, t.opts.Repo, lane)
	if err != nil {
		return false, err
	}
	for _, parent := range parents.Parents {
		_, landed, err := gitx.ReadRef(ctx, t.opts.Repo, gitx.LandedRef(parent))
		if err != nil || !landed {
			return false, err
		}
	}
	return true, nil
}

// stack builds the speculative ladder in memory: each rung merges one more lane, conflicts are ejected at once.
func (t *train) stack(ctx context.Context, base string, items []trainItem) (string, []trainItem, []ejection, error) {
	tip := base
	var clean []trainItem
	var ejected []ejection
	for _, it := range items {
		next, conflict, err := t.rung(ctx, tip, it)
		if err != nil {
			return base, nil, nil, err
		}
		if conflict != "" {
			ejected = append(ejected, ejection{item: it, reason: subagents.EjectConflict, detail: conflict})
			continue
		}
		tip, clean = next, append(clean, it)
	}
	return tip, clean, ejected, nil
}

// rung returns the commit after landing it on tip, or conflict output when the merge does not apply cleanly.
func (t *train) rung(ctx context.Context, tip string, it trainItem) (string, string, error) {
	lane := it.entry.TipOID
	// One merge base answers both ancestry questions: it equals whichever side the other already contains.
	base, err := gitx.MergeBase(ctx, t.opts.Repo, tip, lane)
	if err != nil {
		return "", "", err
	}
	if base == lane {
		return tip, "", nil
	}
	if base == tip {
		return lane, "", nil
	}
	merged, err := gitx.MergeTree(ctx, t.opts.Repo, tip, lane)
	if err != nil {
		return "", "", err
	}
	if merged.Conflicted {
		return "", tailOutput(merged.Output), nil
	}
	commit, err := commitTree(ctx, t.opts.Repo, merged.Tree, tip, lane, "Land lane "+string(it.lane))
	return commit, "", err
}

// commitTree writes a merge commit object without touching any ref, index or checkout.
func commitTree(ctx context.Context, repo, tree, first, second, message string) (string, error) {
	out, err := proc.Git(ctx, repo, "commit-tree", tree, "-p", first, "-p", second, "-m", message)
	if err != nil {
		return "", fmt.Errorf("speculative merge commit: %w", err)
	}
	return out, nil
}

// syncCheckout updates a worktree that has the target checked out; git refuses to overwrite local edits.
func (t *train) syncCheckout(ctx context.Context, before, after string) {
	trees, err := gitx.WorktreeList(ctx, t.opts.Repo)
	if err != nil {
		t.warn("list worktrees after landing: " + err.Error())
		return
	}
	for _, tree := range trees {
		if tree.Branch != t.targetRef() || tree.Bare {
			continue
		}
		if _, err := proc.Git(ctx, tree.Path, "read-tree", "-m", "-u", before, after); err != nil {
			t.warn(fmt.Sprintf("%s checkout at %s not updated; run git reset --keep: %v", t.opts.Target, tree.Path, err))
		}
	}
}

func (t *train) targetRef() string { return "refs/heads/" + t.opts.Target }

func (t *train) warn(message string) { t.result.Warnings = append(t.result.Warnings, message) }

// tailOutput keeps the last 4 KiB of command output so receipts stay small.
func tailOutput(output string) string {
	const limit = 4096
	output = strings.TrimSpace(output)
	if len(output) > limit {
		output = "..." + output[len(output)-limit:]
	}
	return output
}

// nowUTC is the receipt clock, always UTC.
func nowUTC() time.Time { return time.Now().UTC() }
