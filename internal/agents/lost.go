package agents

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// lostTakeoverTask is what a takeover asks; the resumed vendor session already holds the original task.
const lostTakeoverTask = "Your previous run stopped before it finished. Continue the task from where you stopped and finish it."

// readDispatchFile loads one dispatch record from dir.
func readDispatchFile(dir string, id ids.DispatchID) (subagents.Dispatch, error) {
	var d subagents.Dispatch
	raw, err := os.ReadFile(filepath.Join(dir, string(id)+".json"))
	if err != nil {
		return d, fmt.Errorf("read dispatch %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, fmt.Errorf("parse dispatch %s: %w", id, err)
	}
	return d, nil
}

// applyTakeover fills a --takeover dispatch from the prior record: its agent, workdir, login and model, so the
// vendor session can resume; route flags the caller set win. It returns the positional task to use.
func applyTakeover(df *dispatchFlags, pos []string) ([]string, error) {
	if df.takeover == "" {
		return pos, nil
	}
	prev, err := readDispatchFile(DispatchDir(), ids.DispatchID(df.takeover))
	if err != nil {
		return pos, err
	}
	df.agent = cmp.Or(df.agent, string(prev.Route.Agent))
	df.workdir = cmp.Or(df.workdir, prev.CWD)
	if df.rf.Provider == "" && df.rf.Profile == "" && df.rf.Model == "" && df.rf.Pool == "" && df.rf.Tier == "" {
		df.rf.Provider, df.rf.Profile = string(prev.Route.Provider), string(prev.Route.Profile)
		df.rf.Model, df.rf.Runner = string(prev.Route.Model), cmp.Or(df.rf.Runner, string(prev.Route.Runner))
	}
	df.role = cmp.Or(df.role, string(prev.Role))
	df.agentType = cmp.Or(df.agentType, prev.AgentType)
	if len(pos) == 0 {
		pos = []string{lostTakeoverTask}
	}
	return pos, nil
}

// takeOverLost starts one background takeover of each record a sweep just marked lost (owner, 2026-12-13, D3).
// A takeover is never itself taken over, and a record with no session is left for the owner's main session.
func takeOverLost(dir string, changes []tree.Change) {
	if filepath.Clean(dir) != filepath.Clean(DispatchDir()) {
		return // a takeover reads its prior from the default directory; a sweep over another --dir only reports
	}
	for _, c := range changes {
		if c.To != status.DispatchLost || c.Trace.TakeoverOf != "" {
			continue
		}
		prev, err := readDispatchFile(dir, c.ID)
		if err != nil || prev.SessionID == "" || !claimTakeover(dir, c.ID) {
			continue
		}
		if err := startTakeover(prev); err != nil {
			markTakeoverFailed(dir, prev.ID, err)
		}
	}
}

// markTakeoverFailed writes the failure beside the record and touches the record, so the owner's next stranded scan
// (hooks/claims) sees it even when that scan ran between the loss and this write.
func markTakeoverFailed(dir string, id ids.DispatchID, err error) {
	_ = os.WriteFile(filepath.Join(dir, string(id)+subagents.TakeoverFailedSuffix), []byte(err.Error()+"\n"), 0o600)
	now := time.Now()
	_ = os.Chtimes(filepath.Join(dir, string(id)+".json"), now, now)
}

// claimTakeover creates <id>.takeover once, so sweeps that see the same lost record start one takeover between them.
func claimTakeover(dir string, id ids.DispatchID) bool {
	f, err := os.OpenFile(filepath.Join(dir, string(id)+".takeover"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// startTakeover runs `agents dispatch --background --takeover <id>` detached, as the prior's owner session, so its
// row shows in that session's dispatch band; the sweep that found the loss does not wait for it.
func startTakeover(prev subagents.Dispatch) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("takeover of %s: %w", prev.ID, err)
	}
	cmd := exec.Command(exe, "agents", "dispatch", "--background", "--format", "json", "--takeover", string(prev.ID))
	cmd.Dir = prev.CWD
	cmd.Env = append(os.Environ(), hostSessionEnv+"="+prev.Owner, DispatchIDEnv+"=")
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("takeover of %s: %w", prev.ID, err)
	}
	return cmd.Process.Release()
}
