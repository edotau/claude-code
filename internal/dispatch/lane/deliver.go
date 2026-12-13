package lane

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// DeliverOpts lands one finished work lane on its target branch through the train.
type DeliverOpts struct {
	Reviewed      string
	BeforeEnqueue func(string) error
	Repo          string
	Lane          subagents.Lane
	Message       string
	Gate          string        // train gate; empty is go build ./... && go vet ./...
	Wait          time.Duration // how long to wait on another leader's train; 0 is 10 minutes
}

// Delivery is what Deliver did: the lane's commit, and whether the target carries it or why it does not.
type Delivery struct {
	Tip     string `json:"tip,omitempty"`
	Ejected bool   `json:"ejected,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Landed  bool   `json:"landed"`
	Reason  string `json:"reason,omitempty"`
}

// Deliver commits the lane's edits when every edited path is under its Owns, then queues the branch tip and runs
// the train until the target carries it or the train ejects it. A tip already on the target is landed as it is.
func Deliver(ctx context.Context, o DeliverOpts) (Delivery, error) {
	var files []string
	var err error
	if o.Reviewed == "" {
		files, err = editedFiles(ctx, o.Lane.Path)
	} else {
		var dirty string
		dirty, err = proc.Git(ctx, o.Lane.Path, "status", "--porcelain", "--untracked-files=all")
		if err == nil && dirty != "" {
			return Delivery{Reason: "collector has edits after review"}, nil
		}
	}
	if err != nil {
		return Delivery{}, err
	}
	var d Delivery
	if len(files) > 0 {
		if out := outsideOwns(o.Lane.Owns, files); len(out) > 0 {
			return Delivery{Reason: "edited outside owns: " + strings.Join(out, ", ")}, nil
		}
		if d.Commit, err = Commit(ctx, o.Lane.Path, o.Message); err != nil {
			return d, err
		}
	}
	tip, err := gitx.RevParse(ctx, o.Repo, "refs/heads/"+o.Lane.Branch+"^{commit}")
	if err != nil {
		return d, err
	}
	d.Tip = tip
	if o.Reviewed != "" && tip != o.Reviewed {
		d.Reason = fmt.Sprintf("collector moved from reviewed %s to %s", o.Reviewed, tip)
		return d, nil
	}
	if d.Landed, err = gitx.IsAncestor(ctx, o.Repo, tip, "refs/heads/"+o.Lane.Target); err != nil || d.Landed {
		if err == nil && len(files) == 0 && strings.TrimSpace(o.Gate) != "" {
			return gateUnedited(ctx, o, d)
		}
		return d, err
	}
	if _, err := enqueueTip(ctx, o.Repo, string(o.Lane.Name), tip, o.BeforeEnqueue); err != nil {
		return d, err
	}
	return awaitLanding(ctx, o, d, tip)
}

// gateUnedited runs the gate in a lane that edited nothing, so a read-only task's verify still decides its outcome.
func gateUnedited(ctx context.Context, o DeliverOpts, d Delivery) (Delivery, error) {
	res, err := RunGate(ctx, o.Lane.Path, o.Gate)
	if err != nil {
		return d, err
	}
	if !res.Passed {
		d.Landed = false
		d.Reason = fmt.Sprintf("gate %q failed (exit %d): %s", o.Gate, res.ExitCode, strings.TrimSpace(res.Output))
	}
	return d, nil
}

// awaitLanding runs the train, or waits on the leader running it, until sha is on the target or was ejected.
func awaitLanding(ctx context.Context, o DeliverOpts, d Delivery, sha string) (Delivery, error) {
	deadline := time.Now().Add(cmp.Or(o.Wait, 10*time.Minute))
	for {
		res, err := RunTrain(ctx, TrainOptions{Repo: o.Repo, Target: o.Lane.Target, Gate: o.Gate})
		if err != nil {
			return d, err
		}
		if i := slices.IndexFunc(res.Ejected, func(r subagents.LandReceipt) bool { return r.Lane == o.Lane.Name }); i >= 0 {
			d.Ejected = res.Ejected[i].TipOID == sha
			d.Reason = fmt.Sprintf("train ejected it (%s): %s", res.Ejected[i].Reason, res.Ejected[i].Detail)
			return d, nil
		}
		landed, err := gitx.IsAncestor(ctx, o.Repo, sha, "refs/heads/"+o.Lane.Target)
		if err != nil || landed {
			d.Landed = landed
			return d, err
		}
		if time.Now().After(deadline) {
			d.Reason = "the train did not land it in time; it stays queued"
			return d, nil
		}
		select {
		case <-ctx.Done():
			return d, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// editedFiles stages every change in dir, untracked files included, and lists the staged paths.
func editedFiles(ctx context.Context, dir string) ([]string, error) {
	if _, err := proc.Git(ctx, dir, "add", "--all"); err != nil {
		return nil, err
	}
	out, err := proc.Git(ctx, dir, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// outsideOwns lists the files no Owns entry covers; an entry that does not parse covers nothing.
func outsideOwns(owns, files []string) []string {
	pats := make([]pattern, 0, len(owns))
	for _, raw := range owns {
		if p, err := parsePattern(raw); err == nil {
			pats = append(pats, p)
		}
	}
	var out []string
	for _, f := range files {
		if !slices.ContainsFunc(pats, func(p pattern) bool { return p.match(f) }) {
			out = append(out, f)
		}
	}
	return out
}
