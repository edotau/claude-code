package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// CreateOrReuse creates a new lane or ensures an existing review/reusable lane is ready.
func CreateOrReuse(
	ctx context.Context, repo, slug, base, root, role string, reuse bool, parents []string,
) (subagents.Lane, bool, error) {
	opts := CreateOpts{
		Repo: repo, Slug: ids.LaneName(slug), Base: base, Root: root,
		Role: subagents.LaneRole(strings.TrimSpace(role)), Reuse: reuse,
	}
	for _, parent := range parents {
		opts.Parents = append(opts.Parents, ids.LaneName(parent))
	}
	if opts.Reuse || opts.Role == subagents.LaneReview || IsReviewFixSlug(slug) {
		return Ensure(ctx, opts)
	}
	ln, err := Create(ctx, opts)
	return ln, false, err
}

// EnqueueOn queues on the lane's recorded target via Enqueue; another target queues the same tip there.
func EnqueueOn(ctx context.Context, repo, laneName, target string) (gitx.QueueEntry, error) {
	if target == "" {
		return Enqueue(ctx, repo, laneName)
	}
	name := ids.LaneName(laneName)
	record, _, ok, err := Load(ctx, repo, name)
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	if !ok || record.Target == target {
		return Enqueue(ctx, repo, laneName)
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+record.Branch+"^{commit}")
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	ref, err := gitx.Enqueue(ctx, repo, target, name, tip, time.Now())
	return gitx.QueueEntry{Ref: ref, TipOID: tip}, err
}

// CleanLanded removes each landed lane worktree and appends any non-fatal removal error to warnings.
func CleanLanded(ctx context.Context, repo string, landed []subagents.LandReceipt, warnings *[]string) {
	for _, receipt := range landed {
		if err := Remove(ctx, repo, string(receipt.Lane), false); err != nil && warnings != nil {
			*warnings = append(*warnings, fmt.Sprintf("clean %s: %v", receipt.Lane, err))
		}
	}
}

type laneCreateIn struct {
	Repo    string   `json:"repo"`
	Lane    string   `json:"lane"`
	Base    string   `json:"base"`
	Root    string   `json:"root"`
	Role    string   `json:"role"`
	Reuse   bool     `json:"reuse"`
	Parents []string `json:"parents"`
}

type laneCreateOut struct {
	WorktreeDir string `json:"worktree_dir"`
	Branch      string `json:"branch"`
	Target      string `json:"target"`
	ParentRef   string `json:"parent_ref"`
	Reused      bool   `json:"reused,omitempty"`
}

type laneGateIn struct {
	WorktreeDir string   `json:"worktree_dir"`
	Dir         string   `json:"dir"`
	Command     []string `json:"command"`
}

type laneGateOut struct {
	Passed   bool   `json:"passed"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
}

type laneTrainIn struct {
	Repo    string `json:"repo"`
	Lane    string `json:"lane"`
	Target  string `json:"target"`
	GateCmd string `json:"gate_cmd"`
	Clean   bool   `json:"clean"`
}

type laneTrainOut struct {
	Result     string `json:"result"`
	ReceiptRef string `json:"receipt_ref"`
	LedgerPath string `json:"ledger_path"`
	Landed     int    `json:"landed"`
	Ejected    int    `json:"ejected"`
}

type laneSweepIn struct {
	Repo   string `json:"repo"`
	DryRun bool   `json:"dry_run"`
}

type laneSweepOut struct {
	Removed  []string `json:"removed"`
	Branches []string `json:"branches"`
	Skipped  int      `json:"skipped"`
}

// RegisterBuiltins binds the lane workflow builtins onto reg.
func RegisterBuiltins(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "lane.create", "create a linked worktree lane and seed build caches",
		func(ctx context.Context, in laneCreateIn) (laneCreateOut, error) {
			repo, err := workflow.RepoRoot(in.Repo)
			if err != nil {
				return laneCreateOut{}, err
			}
			if strings.TrimSpace(in.Lane) == "" {
				return laneCreateOut{}, errors.New("lane.create requires lane name")
			}
			ln, reused, err := CreateOrReuse(ctx, repo, in.Lane, in.Base, in.Root, in.Role, in.Reuse, in.Parents)
			if err != nil {
				return laneCreateOut{}, err
			}
			out := laneCreateOut{WorktreeDir: ln.Path, Branch: ln.Branch, Target: ln.Target, Reused: reused}
			if len(ln.Parents) > 0 {
				out.ParentRef = gitx.ParentRef(ln.Name)
			}
			return out, nil
		})
	workflow.RegisterTyped(reg, "lane.gate", "run build and vet readiness gate inside a lane worktree",
		func(ctx context.Context, in laneGateIn) (laneGateOut, error) {
			dir := cmp.Or(in.WorktreeDir, in.Dir)
			if dir == "" {
				return laneGateOut{}, errors.New("lane.gate requires worktree_dir")
			}
			res, err := RunGate(ctx, dir, in.Command...)
			if err != nil {
				return laneGateOut{}, err
			}
			return laneGateOut{Passed: res.Passed, ExitCode: res.ExitCode, Output: res.Output}, nil
		})
	registerLaneTrainAndSweep(reg)
}

func registerLaneTrainAndSweep(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "lane.train", "enqueue lane and run the speculative merge train",
		func(ctx context.Context, in laneTrainIn) (laneTrainOut, error) {
			repo, err := workflow.RepoRoot(in.Repo)
			if err != nil {
				return laneTrainOut{}, err
			}
			target := strings.TrimPrefix(in.Target, "refs/heads/")
			if in.Lane != "" {
				entry, err := EnqueueOn(ctx, repo, in.Lane, target)
				if err != nil {
					return laneTrainOut{}, err
				}
				target = entry.Ref.Target()
			}
			res, err := RunTrain(ctx, TrainOptions{Repo: repo, Target: target, Gate: in.GateCmd})
			if err != nil {
				return laneTrainOut{}, err
			}
			if in.Clean {
				CleanLanded(ctx, repo, res.Landed, nil)
			}
			out := buildTrainOut(res, in.Lane, repo)
			if out.ReceiptRef == "" && in.Lane != "" {
				return laneTrainOut{}, fmt.Errorf("lane.train: no matching receipt on target %q for lane %q", target, in.Lane)
			}
			return out, nil
		})
	workflow.RegisterTyped(reg, "lane.sweep", "remove merged worktrees whose owner process is dead",
		func(ctx context.Context, in laneSweepIn) (laneSweepOut, error) {
			repo, err := workflow.RepoRoot(in.Repo)
			if err != nil {
				return laneSweepOut{}, err
			}
			rep, err := Sweep(ctx, repo, SweepOptions{DryRun: in.DryRun})
			if err != nil {
				return laneSweepOut{}, err
			}
			return laneSweepOut{
				Removed: workflow.NonNil(rep.Removed), Branches: workflow.NonNil(rep.Branches), Skipped: len(rep.Skipped),
			}, nil
		})
}

func buildTrainOut(res TrainResult, laneName, repo string) laneTrainOut {
	out := laneTrainOut{Landed: len(res.Landed), Ejected: len(res.Ejected)}
	for _, r := range res.Ejected {
		if laneName == "" || string(r.Lane) == laneName {
			out.Result = "ejected"
			out.ReceiptRef = gitx.EjectedRef(r.Lane)
			out.LedgerPath = gitx.ReceiptPath("", repo, r.At)
			return out
		}
	}
	for _, r := range res.Landed {
		if laneName == "" || string(r.Lane) == laneName {
			out.Result = "landed"
			out.ReceiptRef = gitx.LandedRef(r.Lane)
			out.LedgerPath = gitx.ReceiptPath("", repo, r.At)
			return out
		}
	}
	if laneName == "" {
		out.Result = "landed"
	}
	return out
}
