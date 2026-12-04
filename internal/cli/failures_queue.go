package cli

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const queueOverlay = `{"agent":"claude","pool":"databricks"}`

var jobStartedRe = regexp.MustCompile(`job (\S+) started`)

// queueSweep files lost dispatch records as dispatch failures (once each) and settles finished jobs' states.
func queueSweep(root string) {
	recs, _ := worktree.ListFailures(root)
	fileLostDispatches(root, recs)
	for _, f := range recs {
		if f.State != worktree.JobRunning || f.Job == "" {
			continue
		}
		rec, err := agent.LoadRecord(f.Job)
		if err != nil || rec.Alive() {
			continue
		}
		switch {
		case rec.Status != "ok":
			_ = worktree.SetFailureJob(root, f.ID, worktree.JobFailed, f.Job)
		case laneLanded(rec.Repo, "fail-"+f.ID):
			_ = worktree.SetFailureJob(root, f.ID, worktree.JobLanded, f.Job)
		} // an ok job whose lane is not yet merged stays running until it lands
	}
}

// laneLanded reports whether branch worktree-<lane> is an ancestor of HEAD in repo (merged, not just dispatched).
func laneLanded(repo, lane string) bool {
	if repo == "" {
		return false
	}
	cmd := exec.CommandContext(context.Background(), "git", "-C", repo, "merge-base", "--is-ancestor", "worktree-"+lane, "HEAD")
	return cmd.Run() == nil
}

// fileLostDispatches files each lost dispatch record of the last day once, unless recs already hold it.
func fileLostDispatches(root string, recs []worktree.Failure) {
	known := map[string]bool{}
	for _, f := range recs {
		known[f.ID] = true
	}
	for _, r := range agent.RecordsSince(time.Now().Add(-24 * time.Hour)) {
		subject := "dispatch_lost " + r.Agent + " " + r.ID
		if r.Status != "lost" || known[worktree.FailureID(worktree.FailDispatch, subject)] {
			continue
		}
		_, _ = worktree.ReportFailure(root, worktree.Failure{Kind: worktree.FailDispatch, Subject: subject,
			Summary: r.Error, Log: filepath.Join(paths.DispatchDir(), r.ID+".json")})
	}
}

// startLane makes lane and starts the background job there with brief on stdin; it returns the lane dir and job id.
func startLane(lane, brief string, argv []string) (dir, job string, err error) {
	self, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	ctx := context.Background()
	out, err := exec.CommandContext(ctx, self, "worktree", "create", lane).Output()
	if err != nil {
		return "", "", fmt.Errorf("worktree create: %w", err)
	}
	text := strings.TrimSpace(string(out))
	dir = text[strings.LastIndexByte(text, '\n')+1:]
	cmd := exec.CommandContext(ctx, self, argv...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(brief)
	out, err = cmd.Output()
	m := jobStartedRe.FindSubmatch(out)
	if err != nil || m == nil {
		return dir, "", fmt.Errorf("agents ask --background: %v %s", err, out)
	}
	if job = string(m[1]); job == "" {
		return dir, "", fmt.Errorf("agents ask --background: no job id in %q", out)
	}
	return dir, job, nil
}

// removeLane removes lane via worktree clean; without --force it refuses a lane holding unmerged work.
func removeLane(lane string) {
	self, err := os.Executable()
	if err != nil {
		return
	}
	_ = exec.CommandContext(context.Background(), self, "worktree", "clean", lane).Run()
}

// queueBrief is the narrow task brief of f's job.
func queueBrief(f worktree.Failure) string {
	return fmt.Sprintf("Fix the %s failure %s.\n\nSummary: %s\nEvidence: %s\nRead the evidence first; change only what the failure needs.\n",
		f.Kind, f.Subject, f.Summary, cmp.Or(f.Log, "none recorded"))
}

// runFailureJob claims f, makes a lane for it and starts the background job there, recording the job id.
func runFailureJob(root string, f worktree.Failure, session string, dry bool) int {
	brief, lane := queueBrief(f), "fail-"+f.ID
	argv := []string{"agents", "ask", "--background", "--overlay", queueOverlay, "-"}
	if dry {
		fmt.Printf("lane: claude-code worktree create %s\ncommand: claude-code %s  (cwd: the lane)\nbrief:\n%s", lane, strings.Join(argv, " "), brief)
		return 0
	}
	if f.State != worktree.JobQueued {
		return helptext.FailUsage("failures claim: %s is %s, not queued", f.ID, f.State)
	}
	me := worktree.SessionSlug(session)
	if holder, err := worktree.ClaimFailure(root, f.ID, me); err != nil || holder != me {
		if err != nil {
			return helptext.Fail("failures claim: %v", err)
		}
		fmt.Fprintf(os.Stderr, "held by %s\n", holder)
		return helptext.ExitAuth
	}
	dir, job, err := startLane(lane, brief, argv)
	if err != nil { // no job started: drop the new lane and requeue so the next claim --run can retry
		if dir != "" {
			removeLane(lane)
		}
		_ = worktree.SetFailureJob(root, f.ID, worktree.JobQueued, "")
		_ = worktree.ReleaseFailure(root, f.ID, me)
		return helptext.Fail("failures claim --run: %v", err)
	}
	if err := worktree.SetFailureJob(root, f.ID, worktree.JobRunning, job); err != nil {
		// the worker is live: keep the claim and state so no one else takes the failure, and name the job
		return helptext.Fail("failures claim --run: job %s started in %s but recording it failed: %v", job, dir, err)
	}
	fmt.Printf("job %s started in %s\n", job, dir)
	return 0
}
