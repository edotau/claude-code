package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
)

var (
	retryMu        sync.Mutex
	retriesRunning = map[string]bool{}
	retryChildren  = map[string]bool{}
)

// serveRetry answers POST RetryPath: validates cached Databricks rows and runs the retry on the first healthy one.
func (r *Router) serveRetry(w http.ResponseWriter, req *http.Request) {
	switch {
	case !r.secretOK(req):
		r.refuse(w, req, http.StatusUnauthorized, "proxy: missing or wrong client secret")
	case req.Method != http.MethodPost:
		r.refuse(w, req, http.StatusMethodNotAllowed, "proxy: POST only")
	default:
		r.handleRetry(w, req)
	}
}

func (r *Router) handleRetry(w http.ResponseWriter, req *http.Request) {
	var in proxy.RetryRequest
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in) != nil || strings.TrimSpace(in.ID) == "" {
		writeError(w, http.StatusBadRequest, "proxy: want POST with a JSON id")
		return
	}
	rec, err := agent.LoadRecord(in.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, "proxy: retry: "+err.Error())
		return
	}
	if conflict := retryConflict(rec); conflict != "" {
		writeError(w, http.StatusConflict, "proxy: retry: "+conflict)
		return
	}
	if !beginRetry(rec.ID) {
		writeError(w, http.StatusConflict, "proxy: retry: a retry of "+rec.ID+" is already running")
		return
	}
	fid := worktree.FailureID(worktree.FailDispatch, rec.ID)
	_ = worktree.SetFailureJob(worktree.FailuresDir(), fid, "running", "")
	b, _ := json.Marshal(proxy.RetryReply{Accepted: true})
	writeJSON(w, http.StatusAccepted, b)
	go r.runAcceptedRetry(rec, in.Repo, fid)
}

// runAcceptedRetry resolves the first healthy Databricks row off the request path so the hook ack stays fast.
func (r *Router) runAcceptedRetry(rec agent.Record, repo, fid string) {
	rows, skipped := agent.HealthyRows(retryModel(rec), r.now())
	if len(rows) == 0 {
		endRetry(rec.ID)
		fmt.Fprintf(r.log, "proxy: retry %s: %s\n", rec.ID, skippedReason(skipped))
		_ = worktree.SetFailureJob(worktree.FailuresDir(), fid, "failure", "")
		return
	}
	runDispatchRetry(rec, repo, rows[0], fid)
}

func retryConflict(rec agent.Record) string {
	if rec.RetryOf != "" || rec.TakeoverOf != "" || agent.ResumedFrom(rec.ID) != "" || isRetryChild(rec.ID) {
		return "dispatch " + rec.ID + " is already a retry"
	}
	if agent.ResendClaimed(rec.ID) || retryRunning(rec.ID) {
		return "a retry of " + rec.ID + " is already running"
	}
	return ""
}

func isRetryChild(id string) bool {
	retryMu.Lock()
	hit := retryChildren[id]
	retryMu.Unlock()
	if hit {
		return true
	}
	recs, _ := worktree.ListFailures(worktree.FailuresDir())
	for _, r := range recs {
		if r.Job == id {
			return true
		}
	}
	return false
}

func retryRunning(id string) bool {
	retryMu.Lock()
	defer retryMu.Unlock()
	return retriesRunning[id]
}

func beginRetry(id string) bool {
	retryMu.Lock()
	defer retryMu.Unlock()
	if retriesRunning[id] {
		return false
	}
	retriesRunning[id] = true
	return true
}

func endRetry(id string) {
	retryMu.Lock()
	delete(retriesRunning, id)
	retryMu.Unlock()
}

func noteRetryChild(id string) {
	if id == "" {
		return
	}
	retryMu.Lock()
	retryChildren[id] = true
	retryMu.Unlock()
}

func retryModel(rec agent.Record) string {
	return cmp.Or(rec.Request.Model, rec.Invoked, rec.Model)
}

func skippedReason(skipped []agent.Finding) string {
	if len(skipped) == 0 {
		return "no healthy Databricks row"
	}
	parts := make([]string, 0, len(skipped))
	for _, f := range skipped {
		if f.Profile != "" {
			parts = append(parts, f.Profile+": "+f.String())
		} else {
			parts = append(parts, f.String())
		}
	}
	return strings.Join(parts, "; ")
}

func runDispatchRetry(rec agent.Record, repo, row, fid string) {
	defer endRetry(rec.ID)
	bin, err := paths.SelfBinary()
	if err != nil {
		_ = worktree.SetFailureJob(worktree.FailuresDir(), fid, "failure", "")
		return
	}
	tmp, _ := os.MkdirTemp("", "opencode-retry-*")
	claim := ""
	if tmp != "" {
		defer func() { _ = os.RemoveAll(tmp) }()
		claim = filepath.Join(tmp, "claim")
	}
	overlay := fmt.Sprintf(`{"agent":"opencode","provider":"databricks","profile":%q}`, row)
	cmd := exec.CommandContext(context.Background(), bin, "agents", "dispatch", "--retry", rec.ID, "--overlay", overlay, "--fallback", "none")
	proc.OwnGroup(cmd)
	cmd.Dir = cmp.Or(repo, rec.Repo, rec.Cwd)
	if claim != "" {
		cmd.Env = append(os.Environ(), agent.DispatchClaimEnv+"="+claim)
	}
	err = cmd.Run()
	retryID := claimedRetryID(claim, rec.ID)
	noteRetryChild(retryID)
	state := "complete"
	if err != nil {
		state = "failure"
	}
	_ = worktree.SetFailureJob(worktree.FailuresDir(), fid, state, retryID)
}

func claimedRetryID(claim, origID string) string {
	if claim != "" {
		if b, err := os.ReadFile(claim); err == nil {
			if id := strings.TrimSpace(string(b)); id != "" {
				return id
			}
		}
	}
	id, _ := agent.ResumedAs(origID)
	return id
}
