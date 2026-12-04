package cli

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const queueOverlay = `{"agent":"claude","pool":"databricks"}`

// queueSweep files lost dispatch records as dispatch failures (once each) and settles finished jobs' states.
func queueSweep(root string) {
	recs, _ := worktree.ListFailures(root)
	fileLostDispatches(root, recs)
	for _, f := range recs {
		if f.State != worktree.JobRunning || f.Job == "" {
			continue
		}
		rec, err := agent.LoadRecord(f.Job)
		if errors.Is(err, os.ErrNotExist) { // the job left no record: nothing will ever settle it, so it failed
			_ = worktree.SettleFailureJob(root, f.ID, f.Job, worktree.JobFailed)
			continue
		}
		if err != nil || rec.Alive() {
			continue
		}
		state := worktree.JobFailed
		if rec.Status == "ok" {
			state = worktree.JobDone
		}
		_ = worktree.SettleFailureJob(root, f.ID, f.Job, state)
	}
}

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

// queueBrief is the narrow task brief of f's job.
func queueBrief(f worktree.Failure) string {
	return fmt.Sprintf("Fix the %s failure %s.\n\nSummary: %s\nEvidence: %s\nRead the evidence first; change only what the failure needs.\n",
		f.Kind, f.Subject, f.Summary, cmp.Or(f.Log, "none recorded"))
}

// printClaimRecipe prints the human-driven steps that fix f in its own lane; it claims and starts nothing.
func printClaimRecipe(f worktree.Failure) {
	lane := "fail-" + f.ID + "-" + strconv.FormatInt(time.Now().Unix(), 36) // one lane per attempt
	argv := []string{"agents", "dispatch", "--background", "--overlay", queueOverlay, "-"}
	if f.Repo != "" {
		fmt.Printf("0. cd %s\n", textutil.QuoteSH(f.Repo))
	} else {
		fmt.Println("0. the record names no repo, so run these from the repo the failure belongs to")
	}
	fmt.Printf("1. claude-code worktree create %s\n2. in that lane: claude-code %s  (brief on stdin, below)\n"+
		"3. claude-code failures claim %s --job <job-id>\nbrief:\n%s", lane, textutil.ShellJoin(argv), f.ID, queueBrief(f))
}
