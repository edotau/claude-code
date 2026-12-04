package cli

import (
	"cmp"
	"context"
	"errors"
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
		if rec.Status != "ok" {
			_ = worktree.SetFailureJob(root, f.ID, worktree.JobFailed, f.Job)
			continue
		}
		// merged, or branch deleted by land/collapse: JobLanded is the durable evidence; else stay running
		if st := laneLanded(rec.Repo, "fail-"+f.ID); st == laneMerged || st == laneGone {
			_ = worktree.SetFailureJob(root, f.ID, worktree.JobLanded, f.Job)
		}
	}
}

// laneStatus is what laneLanded learned about a lane branch.
type laneStatus int

const (
	laneUnknown  laneStatus = iota // no repo, or git failed: change nothing
	laneUnmerged                   // branch exists and is not in the landing branch
	laneMerged                     // branch is an ancestor of the landing branch
	laneGone                       // branch no longer exists in the canonical repo
)

// gitTimeout bounds each git or self-invocation the queue makes outside the background job.
const gitTimeout = 30 * time.Second

// landingBranch is repo's main worktree and the branch checked out there (never a lane's own HEAD).
func landingBranch(ctx context.Context, repo string) (mainDir, landing string, ok bool) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "list", "--porcelain").Output()
	first, _, _ := strings.Cut(string(out), "\n")
	mainDir, ok = strings.CutPrefix(first, "worktree ")
	if err != nil || !ok || mainDir == "" {
		return "", "", false
	}
	out, err = exec.CommandContext(ctx, "git", "-C", mainDir, "symbolic-ref", "--quiet", "--short", "HEAD").Output()
	landing = strings.TrimSpace(string(out))
	return mainDir, landing, err == nil && landing != ""
}

// laneLanded checks branch worktree-<lane> against the landing branch of repo's main worktree.
func laneLanded(repo, lane string) laneStatus {
	if repo == "" {
		return laneUnknown
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	mainDir, landing, ok := landingBranch(ctx, repo)
	branch := "worktree-" + lane
	switch {
	case !ok:
		return laneUnknown
	case landing == branch:
		return laneUnmerged
	}
	err := exec.CommandContext(ctx, "git", "-C", mainDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Run()
	if code := exitCode(err); code != 0 {
		if code == 1 {
			return laneGone
		}
		return laneUnknown
	}
	err = exec.CommandContext(ctx, "git", "-C", mainDir, "merge-base", "--is-ancestor", "refs/heads/"+branch, "refs/heads/"+landing).Run()
	switch exitCode(err) {
	case 0:
		return laneMerged
	case 1:
		return laneUnmerged
	}
	return laneUnknown
}

// exitCode is err's process exit code: 0 for nil, -1 when the process did not run or exit normally.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	return -1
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

// startLane makes lane and starts its background job; preLaunch marks an error before the job command ran.
func startLane(lane, brief string, argv []string) (dir, job string, preLaunch bool, err error) {
	self, err := os.Executable()
	if err != nil {
		return "", "", true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	out, err := exec.CommandContext(ctx, self, "worktree", "create", lane).Output()
	cancel()
	if err != nil {
		return "", "", true, fmt.Errorf("worktree create: %w", err)
	}
	text := strings.TrimSpace(string(out))
	dir = text[strings.LastIndexByte(text, '\n')+1:]
	cmd := exec.CommandContext(context.Background(), self, argv...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(brief)
	out, err = cmd.Output()
	m := jobStartedRe.FindSubmatch(out)
	if err != nil || m == nil {
		return dir, "", false, fmt.Errorf("agents ask --background: %v %s", err, out)
	}
	if job = string(m[1]); job == "" {
		return dir, "", false, fmt.Errorf("agents ask --background: no job id in %q", out)
	}
	return dir, job, false, nil
}

// queueBrief is the narrow task brief of f's job.
func queueBrief(f worktree.Failure) string {
	return fmt.Sprintf("Fix the %s failure %s.\n\nSummary: %s\nEvidence: %s\nRead the evidence first; change only what the failure needs.\n",
		f.Kind, f.Subject, f.Summary, cmp.Or(f.Log, "none recorded"))
}

// launchFailed settles a failed startLane: requeue and release only when no worker can have started.
func launchFailed(root, id, me, dir string, preLaunch bool, err error) int {
	if preLaunch { // worktree create never yielded a lane dir, so there is no lane to remove
		_ = worktree.SetFailureJob(root, id, worktree.JobQueued, "")
		_ = worktree.ReleaseFailure(root, id, me)
		return helptext.Fail("failures claim --run: %v", err)
	}
	// a worker may be live: keep the lane, the claim and a running state so nothing relaunches it
	_ = worktree.SetFailureJob(root, id, worktree.JobRunning, "")
	return helptext.Fail("failures claim --run: launch outcome unknown, lane %s kept and claim held: %v", dir, err)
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
	dir, job, preLaunch, err := startLane(lane, brief, argv)
	if err != nil {
		return launchFailed(root, f.ID, me, dir, preLaunch, err)
	}
	if err := worktree.SetFailureJob(root, f.ID, worktree.JobRunning, job); err != nil {
		// the worker is live: keep the claim and state so no one else takes the failure, and name the job
		return helptext.Fail("failures claim --run: job %s started in %s but recording it failed: %v", job, dir, err)
	}
	fmt.Printf("job %s started in %s\n", job, dir)
	return 0
}
