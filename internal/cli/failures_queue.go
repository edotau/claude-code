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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const queueOverlay = `{"agent":"claude","pool":"databricks"}`

var jobStartedRe = regexp.MustCompile(`job (\S+) started`)

// queueSweep files lost dispatch records as dispatch failures (once each) and settles finished jobs' states.
func queueSweep(root string) {
	recs, _ := worktree.ListFailures(root)
	fileLostDispatches(root, recs)
	for _, f := range recs {
		if f.State == worktree.JobRunning && f.Job == "" {
			requeueStale(root, f.ID)
			continue
		}
		if f.State != worktree.JobRunning {
			continue
		}
		rec, err := agent.LoadRecord(f.Job)
		if errors.Is(err, os.ErrNotExist) { // the job left no record: nothing will ever settle it, so it failed
			_ = worktree.SetFailureJob(root, f.ID, worktree.JobFailed, f.Job)
			continue
		}
		if err != nil || rec.Alive() {
			continue
		}
		state := worktree.JobFailed
		if rec.Status == "ok" {
			state = worktree.JobDone
		}
		_ = worktree.SetFailureJob(root, f.ID, state, f.Job)
	}
}

// requeueStale requeues and releases id when its launch was cut off before recording a job.
func requeueStale(root, id string) {
	at, ok := worktree.FailureClaimTime(root, id)
	if !ok || time.Since(at) <= launchStale {
		return
	}
	// under the launch lock, and only while still running with no job and the same claim: never a newer attempt
	_ = paths.WithFileLock(filepath.Join(root, "launch-"+id), func() error { return requeueIfUnchanged(root, id, at) })
}

// laneWorker is the newest dispatch started since at in one of id's fail-<id>-* lanes, whose job id went unrecorded.
func laneWorker(id string, at time.Time) (agent.Record, bool) {
	var found agent.Record
	ok := false
	for _, r := range agent.RecordsSince(at) {
		if strings.HasPrefix(filepath.Base(r.Cwd), "fail-"+id+"-") && (!ok || r.ID > found.ID) {
			found, ok = r, true
		}
	}
	return found, ok
}

// requeueIfUnchanged adopts an unrecorded worker, else requeues id and releases its claim, while still unchanged.
func requeueIfUnchanged(root, id string, at time.Time) error {
	recs, err := worktree.ListFailures(root)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(recs, func(r worktree.Failure) bool { return r.ID == id })
	if i < 0 || recs[i].State != worktree.JobRunning || recs[i].Job != "" {
		return nil
	}
	if now, ok := worktree.FailureClaimTime(root, id); !ok || !now.Equal(at) {
		return nil
	}
	if w, ok := laneWorker(id, at); ok { // the launch did start a worker: adopt its id so the sweep settles its outcome
		return worktree.SetFailureJob(root, id, worktree.JobRunning, w.ID)
	}
	holder, _ := worktree.FailureHolder(root, id)
	if err := worktree.SetFailureJob(root, id, worktree.JobQueued, ""); err != nil {
		return err
	}
	return worktree.ReleaseFailure(root, id, holder)
}

// gitTimeout bounds the worktree create the queue runs outside the background job.
const (
	gitTimeout  = 30 * time.Second
	launchStale = 15 * time.Minute // a running record with no job id this long after its claim was cut off
)

// fileLostDispatches files each lost dispatch record written since the last scan once, unless recs already hold it.
func fileLostDispatches(root string, recs []worktree.Failure) {
	known := map[string]bool{}
	for _, f := range recs {
		known[f.ID] = true
	}
	cursor, start := filepath.Join(root, "lost-cursor"), time.Now()
	since := start.Add(-24 * time.Hour) // no cursor yet: the last day only, so a first scan does not flood the queue
	if raw, err := os.ReadFile(cursor); err == nil {
		if n, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); perr == nil {
			since = time.Unix(0, n)
		}
	}
	// reapLost rewrites a record when it turns lost, so its file mtime passes the cursor even for an old dispatch
	for _, r := range agent.RecordsSince(since) {
		subject := "dispatch_lost " + r.Agent + " " + r.ID
		// an unattributed record has no repo to fix it in, so it is never queued
		if r.Status != "lost" || r.Repo == "" || known[worktree.FailureID(worktree.FailDispatch, subject)] {
			continue
		}
		if _, err := worktree.ReportFailure(root, worktree.Failure{Kind: worktree.FailDispatch, Subject: subject,
			Summary: r.Error, Repo: r.Repo, Log: filepath.Join(paths.DispatchDir(), r.ID+".json")}); err != nil {
			return // keep the old cursor so the next scan retries; known IDs dedupe the ones already filed
		}
	}
	_ = paths.AtomicWrite(cursor, []byte(strconv.FormatInt(start.UnixNano(), 10)), 0o600)
}

// startLane makes lane and starts its background job; preLaunch means no worker started.
func startLane(repo, lane, brief string, argv []string) (dir, job string, preLaunch bool, err error) {
	self, err := os.Executable()
	if err != nil {
		return "", "", true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	create := exec.CommandContext(ctx, self, "worktree", "create", lane)
	create.Dir = repo // "" keeps the caller's cwd
	out, err := create.Output()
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
	if m == nil && err != nil { // background ask prints "job <id> started" before detaching: none means no worker
		return dir, "", true, fmt.Errorf("agents dispatch --background: %w", err)
	}
	if m == nil {
		return dir, "", false, fmt.Errorf("agents dispatch --background: exit 0 but no job id in %q", out)
	}
	if job = string(m[1]); job == "" {
		return dir, "", false, fmt.Errorf("agents dispatch --background: no job id in %q", out)
	}
	return dir, job, false, nil
}

// queueBrief is the narrow task brief of f's job.
func queueBrief(f worktree.Failure) string {
	return fmt.Sprintf("Fix the %s failure %s.\n\nSummary: %s\nEvidence: %s\nRead the evidence first; change only what the failure needs.\n",
		f.Kind, f.Subject, f.Summary, cmp.Or(f.Log, "none recorded"))
}

// launchFailed settles a failed startLane; the queue never deletes a lane, each attempt has its own name.
func launchFailed(root string, f worktree.Failure, me, dir string, preLaunch bool, err error) int {
	id, note := f.ID, ""
	if dir != "" {
		note = "; lane " + dir + " kept (worktree clean removes it once idle)"
	}
	if preLaunch { // no worker started: requeue and release
		if serr := worktree.SetFailureJob(root, id, worktree.JobQueued, ""); serr != nil { // keep the claim: still running
			return helptext.Fail("failures claim --run: %v%s; requeue failed, claim held: %v", err, note, serr)
		}
		if rerr := worktree.ReleaseFailure(root, id, me); rerr != nil {
			note += "; release failed: " + rerr.Error()
		}
		return helptext.Fail("failures claim --run: %v%s", err, note)
	}
	// a worker may be live: keep the claim and a running state so nothing relaunches it before the stale window
	_ = worktree.SetFailureJob(root, id, worktree.JobRunning, "")
	return helptext.Fail("failures claim --run: launch outcome unknown, claim held: %v%s", err, note)
}

// errNotQueued reports that another launch already took the failure, so it owns the claim.
type errNotQueued struct{ msg string }

func (e errNotQueued) Error() string { return e.msg }

// reserveFailure moves id from queued to running under a launch lock, so one launch attempt owns any rollback.
func reserveFailure(root, id string) error {
	return paths.WithFileLock(filepath.Join(root, "launch-"+id), func() error {
		recs, err := worktree.ListFailures(root)
		if err != nil {
			return err
		}
		state := ""
		for _, r := range recs {
			if r.ID == id {
				state = r.State
			}
		}
		if state != worktree.JobQueued {
			return errNotQueued{fmt.Sprintf("%s is %s, not queued (another launch took it)", id, state)}
		}
		return worktree.SetFailureJob(root, id, worktree.JobRunning, "")
	})
}

// runFailureJob claims f, makes a lane for it and starts the background job there, recording the job id.
func runFailureJob(root string, f worktree.Failure, session string, dry bool) int {
	brief, lane := queueBrief(f), "fail-"+f.ID+"-"+strconv.FormatInt(time.Now().UnixNano(), 36) // one lane per attempt
	argv := []string{"agents", "dispatch", "--background", "--overlay", queueOverlay, "-"}
	if dry {
		fmt.Printf("lane: claude-code worktree create %s\ncommand: claude-code %s  (cwd: the lane)\nbrief:\n%s", lane, textutil.ShellJoin(argv), brief)
		return 0
	}
	if f.State != worktree.JobQueued {
		return helptext.FailUsage("failures claim: %s is %s, not queued", f.ID, f.State)
	}
	if f.Repo == "" { // an unattributed record would launch in the caller's repo
		return helptext.FailUsage("failures claim: %s has no repo recorded; run it from its repo by hand", f.ID)
	}
	me := worktree.SessionSlug(session)
	if holder, err := worktree.ClaimFailure(root, f.ID, me); err != nil || holder != me {
		if err != nil {
			return helptext.Fail("failures claim: %v", err)
		}
		fmt.Fprintf(os.Stderr, "held by %s\n", holder)
		return helptext.ExitAuth
	}
	if err := reserveFailure(root, f.ID); err != nil {
		if !errors.As(err, new(errNotQueued)) { // still queued, so no launch owns the claim
			_ = worktree.ReleaseFailure(root, f.ID, me)
		}
		return helptext.FailUsage("failures claim: %v", err)
	}
	dir, job, preLaunch, err := startLane(f.Repo, lane, brief, argv)
	if err != nil {
		return launchFailed(root, f, me, dir, preLaunch, err)
	}
	if err := worktree.SetFailureJob(root, f.ID, worktree.JobRunning, job); err != nil {
		// the worker is live: keep the claim and state so no one else takes the failure, and name the job
		return helptext.Fail("failures claim --run: job %s started in %s but recording it failed: %v", job, dir, err)
	}
	fmt.Printf("job %s started in %s\n", job, dir)
	return 0
}
