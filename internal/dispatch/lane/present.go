package lane

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// Presented says whether finished work is checked out in the project's main folder, and what to do when it is not.
type Presented struct {
	Schema  int    `json:"schema"`
	Branch  string `json:"branch"`
	Path    string `json:"path"`
	Ready   bool   `json:"ready"`
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Text is the one-line report of where the finished work is.
func (p Presented) Text() string {
	if p.Ready {
		return "ready to review in " + p.Path + " on branch " + p.Branch
	}
	return "on branch " + p.Branch + ", not checked out in " + p.Path + " (" + p.Reason + "); to review it there: " + p.Command
}

// Present checks a landed lane's real branch out in the main folder when that hides no commit or edit already there.
func Present(ctx context.Context, repo string, name ids.LaneName) (Presented, bool, error) {
	record, _, ok, err := Load(ctx, repo, name)
	if err != nil || !ok || record.Target != string(name) {
		return Presented{}, false, err
	}
	trees, err := gitx.WorktreeList(ctx, repo)
	if err != nil {
		return Presented{}, false, err
	}
	if len(trees) == 0 || trees[0].Bare {
		return Presented{}, false, nil
	}
	main := trees[0]
	p := Presented{Schema: 1, Branch: record.Target, Path: main.Path}
	if strings.TrimPrefix(main.Branch, "refs/heads/") == p.Branch {
		p.Ready = true
		return p, true, nil
	}
	p.Command = "git -C '" + strings.ReplaceAll(main.Path, "'", `'\''`) + "' switch " + p.Branch
	if p.Reason, err = presentBlocker(ctx, main, p.Branch); err != nil || p.Reason != "" {
		return p, true, err
	}
	if _, err := proc.Git(ctx, main.Path, "switch", "--quiet", p.Branch); err != nil {
		p.Reason = "git would not switch: " + strings.TrimSpace(err.Error())
		return p, true, nil
	}
	p.Ready, p.Command = true, ""
	return p, true, nil
}

// PresentLanded records on res where a lane that landed on its own real branch can be reviewed; a failure is a warning.
func PresentLanded(ctx context.Context, repo string, name ids.LaneName, res *TrainResult) {
	if !slices.ContainsFunc(res.Landed, func(r subagents.LandReceipt) bool { return r.Lane == name }) {
		return
	}
	if p, ok, err := Present(ctx, repo, name); err != nil {
		res.Warnings = append(res.Warnings, "check out "+string(name)+" for review: "+err.Error())
	} else if ok {
		res.Review = &p
	}
}

func presentBlocker(ctx context.Context, main gitx.Worktree, branch string) (string, error) {
	if main.Branch == "" {
		return "that folder is not on a branch", nil
	}
	dirty, err := proc.Git(ctx, main.Path, "--no-optional-locks", "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dirty) != "" {
		return "that folder has uncommitted edits", nil
	}
	contained, err := gitx.IsAncestor(ctx, main.Path, main.Head, "refs/heads/"+branch)
	if err != nil {
		return "", errors.Join(errors.New("compare with the main folder"), err)
	}
	if !contained {
		return "that folder is on " + strings.TrimPrefix(main.Branch, "refs/heads/") + ", which has commits this branch lacks", nil
	}
	return "", nil
}
