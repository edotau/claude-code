// Package train implements the Speculative Ladder Merge Train and non-blocking leader for lanes.
package train

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gate"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/pool"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// QueueItem represents one lane entry in the target branch's land queue.
type QueueItem struct {
	Ref        string
	Lane       string
	TipOID     string
	BaseOID    string
	Parents    []string
	ParentTips map[string]string
	QueuedAt   int64
}

// Outcome records the terminal disposition of a queued lane after a train pass.
type Outcome struct {
	Lane          string
	TipOID        string
	BeforeOID     string
	AfterOID      string
	Reason        string
	ResolverDir   string
	Landed        bool
	Conflict      bool
	GateFailed    bool
	ReviewBlocked bool
	Err           error
	Timing        *Timing // the pass's phase times, set on landed outcomes
}

// EnqueueResult reports the outcome of a non-blocking EnqueueAndRun invocation.
type EnqueueResult struct {
	Queued       bool
	BecameLeader bool
	LeaderPID    int
	Landed       []Outcome
	Ejected      []Outcome
}

// Config configures a speculative merge Train instance.
type Config struct {
	MainDir, LanesRoot, CommonGitDir, TargetBranch string
	Slots, CPUBudget                               int
	NoClean, NoVerify                              bool
	CustomGate                                     string
	SkipReviewCheck                                bool
	AllowNewTests                                  bool // the owner approved the lane's added test functions (R41)
	Out                                            io.Writer
}

// Rung represents one speculative verification step in the merge ladder.
type Rung struct {
	Index       int
	Lanes       []QueueItem
	BaseOID     string
	CommitOID   string
	PerLaneOIDs map[string]string
	Scope       gate.ScopeResult
}

// RungRunner executes verification for a single rung in an acquired pool slot.
type RungRunner func(ctx context.Context, slot *pool.Slot, r Rung) gate.Result

// syncWriter serializes concurrent writes from parallel rungs to cfg.Out.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// Train coordinates lock-free ref queuing, in-memory preflight stacking, and speculative ladder testing.
type Train struct {
	cfg     Config
	out     io.Writer
	git     *gitx.Runner
	rw      *refs.Writer
	pool    *pool.Pool
	gate    *gate.Gate
	reviews *review.Store
	sweeper *sweep.Worker
	runner  RungRunner
	clock   *phaseClock
}

// New initializes a Train with its single-writer ref actor, warm slot pool, gate, and async sweeper.
func New(cfg Config) (*Train, error) {
	norm, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	p, err := pool.New(pool.Config{
		MainDir:   norm.MainDir,
		PoolDir:   filepath.Join(norm.CommonGitDir, "lanes-pool"),
		Slots:     norm.Slots,
		CPUBudget: norm.CPUBudget,
	})
	if err != nil {
		return nil, err
	}
	rw := refs.NewWriter(norm.MainDir)
	sw := sweep.NewWorker(rw, sweep.SweepOptions{
		MainDir:        norm.MainDir,
		LanesRoot:      norm.LanesRoot,
		CommonGitDir:   norm.CommonGitDir,
		TargetRef:      targetBranchRef(norm.TargetBranch),
		DeleteBranches: true,
	})
	var out io.Writer
	if norm.Out != nil {
		out = &syncWriter{w: norm.Out}
	}
	t := &Train{
		cfg:     norm,
		out:     out,
		git:     gitx.New(norm.MainDir),
		rw:      rw,
		pool:    p,
		gate:    gate.New(norm.MainDir, norm.CommonGitDir),
		reviews: review.NewStore(norm.MainDir),
		sweeper: sw,
	}
	t.runner = t.defaultRungRunner
	return t, nil
}

// SetRunner overrides the default gate and pre-merge hook runner for testing.
func (t *Train) SetRunner(fn RungRunner) {
	if fn == nil {
		t.runner = t.defaultRungRunner
		return
	}
	t.runner = fn
}

// Close cleanly shuts down the background sweeper, warm worktree pool, and ref writer.
func (t *Train) Close() error {
	var sweepErr, poolErr, rwErr error
	if t.sweeper != nil {
		sweepErr = t.sweeper.Close()
	}
	if t.pool != nil {
		poolErr = t.pool.Close()
	}
	if t.rw != nil {
		rwErr = t.rw.Close()
	}
	return errors.Join(sweepErr, poolErr, rwErr)
}

// RunOnce executes one full pass of Stage A (preflight), Stage B (ladder), and Stage C (advance).
func (t *Train) RunOnce(ctx context.Context) (landed []Outcome, ejected []Outcome, err error) {
	start := time.Now()
	t.clock = &phaseClock{}
	landed, ejected, err = t.runPass(ctx)
	if len(landed) > 0 {
		t.stampTiming(ctx, landed, t.clock.timing(time.Since(start), lane.LoadFactor(ctx)))
	}
	return landed, ejected, err
}

func (t *Train) runPass(ctx context.Context) (landed []Outcome, ejected []Outcome, err error) {
	items, headOID, err := t.snapshotQueue(ctx)
	if err != nil || len(items) == 0 {
		return nil, nil, err
	}
	pre, err := t.runStageA(ctx, headOID, items)
	landed = append(landed, pre.alreadyLanded...)
	ejected = append(ejected, pre.ejected...)
	if err != nil {
		return landed, ejected, err
	}
	if len(pre.candidates) == 0 {
		return landed, ejected, nil
	}
	green, badOutcome, err := t.runStageB(ctx, headOID, pre.candidates)
	if err != nil {
		return landed, ejected, err
	}
	if badOutcome != nil {
		ejected = append(ejected, *badOutcome)
	}
	if len(green) == 0 {
		return landed, ejected, nil
	}
	advLanded, advEjected, err := t.runStageC(ctx, headOID, green)
	landed = append(landed, advLanded...)
	ejected = append(ejected, advEjected...)
	return landed, ejected, err
}

// ejectQueued writes the receipt and drops the queue ref in one batch; on cancellation or error the item stays queued.
func (t *Train) ejectQueued(ctx context.Context, it QueueItem, out Outcome) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	ctx = context.WithoutCancel(ctx) // once decided, receipt and dequeue must not split mid-transaction
	out.TipOID = it.TipOID
	update, err := t.ejectionUpdate(ctx, out)
	if err != nil {
		return out, err
	}
	ups := []refs.Update{update}
	if it.Ref != "" {
		ups = append(ups, refs.Update{Op: refs.OpDelete, Ref: it.Ref, OldOID: it.TipOID})
	}
	if err := t.rw.Submit(ctx, ups...); err != nil {
		return out, fmt.Errorf("train: record ejection for %s: %w", it.Lane, err)
	}
	return out, nil
}

func (t *Train) ejectionUpdate(ctx context.Context, out Outcome) (refs.Update, error) {
	receipt := refs.EjectionReceipt{
		Lane: out.Lane, TipOID: out.TipOID, Reason: out.Reason, Conflict: out.Conflict,
		ResolverDir: out.ResolverDir, GateFailed: out.GateFailed, ReviewBlocked: out.ReviewBlocked,
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return refs.Update{}, fmt.Errorf("train: encode ejection for %s: %w", out.Lane, err)
	}
	cmd := t.git.Command(ctx, false, "hash-object", "-w", "--stdin")
	cmd.Stdin = bytes.NewReader(data)
	raw, err := proc.OutputCapped(cmd)
	if err != nil {
		return refs.Update{}, fmt.Errorf("train: write ejection for %s: %w", out.Lane, err)
	}
	return refs.Update{Op: refs.OpUpdate, Ref: refs.EjectedRef(out.Lane), NewOID: strings.TrimSpace(string(raw))}, nil
}

// ReadEjection returns a durable receipt; callers compare TipOID before acting on a previous pass's rejection.
func ReadEjection(ctx context.Context, mainDir, laneName string) (Outcome, bool, error) {
	ref := refs.EjectedRef(laneName)
	entries, err := refs.ListPrefix(ctx, mainDir, ref)
	if err != nil {
		return Outcome{}, false, err
	}
	for _, entry := range entries {
		if entry.Ref != ref {
			continue
		}
		out, err := readEjectionBlob(ctx, gitx.New(mainDir), laneName, entry.OID)
		if err != nil {
			return Outcome{}, false, err
		}
		return out, true, nil
	}
	return Outcome{}, false, nil
}

func readEjectionBlob(ctx context.Context, g *gitx.Runner, laneName, blobOID string) (Outcome, error) {
	data, err := g.Read(ctx, "cat-file", "blob", blobOID)
	if err != nil {
		return Outcome{}, err
	}
	var receipt refs.EjectionReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return Outcome{}, fmt.Errorf("train: decode ejection for %s: %w", laneName, err)
	}
	return Outcome{
		Lane: receipt.Lane, TipOID: receipt.TipOID, Reason: receipt.Reason, Conflict: receipt.Conflict,
		ResolverDir: receipt.ResolverDir, GateFailed: receipt.GateFailed, ReviewBlocked: receipt.ReviewBlocked,
	}, nil
}

func normalizeConfig(cfg Config) (Config, error) {
	cfg.MainDir = strings.TrimSpace(cfg.MainDir)
	if cfg.MainDir == "" {
		return Config{}, errors.New("train: MainDir is required")
	}
	g := gitx.New(cfg.MainDir)
	ctx := context.Background()
	if strings.TrimSpace(cfg.CommonGitDir) == "" {
		common, err := g.CommonDir(ctx)
		if err != nil {
			return Config{}, fmt.Errorf("train: resolve common git dir: %w", err)
		}
		cfg.CommonGitDir = common
	}
	if strings.TrimSpace(cfg.LanesRoot) == "" {
		cfg.LanesRoot = paths.LaneRoot(cfg.MainDir)
	}
	if strings.TrimSpace(cfg.TargetBranch) == "" {
		cfg.TargetBranch = detectTargetBranch(ctx, g)
	}
	cfg.TargetBranch = strings.TrimPrefix(strings.TrimSpace(cfg.TargetBranch), "refs/heads/")
	return cfg, nil
}

func detectTargetBranch(ctx context.Context, g *gitx.Runner) string {
	out, err := g.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil {
		if b := strings.TrimSpace(string(out)); b != "" {
			return b
		}
	}
	return "main"
}

func targetBranchRef(branch string) string {
	b := strings.TrimPrefix(strings.TrimSpace(branch), "refs/heads/")
	return "refs/heads/" + cmp.Or(b, "main")
}
