package claims

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// strandedWindow bounds the first scan of an owner's indexed records.
const strandedWindow = 24 * time.Hour

// strandedGrace re-reads records staged just before the mark and renamed in after it; markOnce drops repeats.
const strandedGrace = 2 * time.Second

// strandedTail is how much of a stranded run's partial output the notice quotes: the tail is where it stopped.
const strandedTail = 400

// stranded tells the owner session, once per record, to finish a lost run that could not be taken over.
func (h *handler) stranded(in event.HookInput) string {
	if in.AgentID != "" || strings.TrimSpace(in.SessionID) == "" {
		return ""
	}
	dir := filepath.Join(h.stateDir, "dispatch")
	var notes []string
	for _, d := range changedRecords(dir, in.SessionID, filepath.Join(h.stateDir, "claims", "stranded-"+in.SessionID)) {
		if d.Owner != in.SessionID || !isStranded(dir, d) || !markOnce(filepath.Join(dir, string(d.ID)+".main")) {
			continue
		}
		notes = append(notes, strandedNote(d))
	}
	return strings.Join(notes, "\n")
}

// isStranded holds for a takeover that ended lost or failed, or a lost run with no session or takeover start.
func isStranded(dir string, d subagents.Dispatch) bool {
	if d.Trace.TakeoverOf != "" {
		return d.Status == status.DispatchLost || d.Status == status.DispatchFailed
	}
	if d.Status != status.DispatchLost {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, string(d.ID)+subagents.TakeoverFailedSuffix))
	return d.SessionID == "" || err == nil
}

// changedRecords reads the owner's indexed records written since the scan mark; a folder untouched since then has none.
func changedRecords(dir, owner, mark string) []subagents.Dispatch {
	now := time.Now()
	since := now.Add(-strandedWindow)
	if last, err := os.Stat(mark); err == nil && !last.ModTime().After(now) {
		since = last.ModTime().Add(-strandedGrace)
		if folder, err := os.Stat(dir); err != nil || folder.ModTime().Before(last.ModTime()) {
			return nil
		}
	}
	var out []subagents.Dispatch
	ids, _ := os.ReadFile(filepath.Join(dir, subagents.OwnerIndexDir, owner+".ids"))
	seen := map[string]bool{}
	for id := range strings.SplitSeq(string(ids), "\n") {
		if id = strings.TrimSpace(id); id == "" || seen[id] {
			continue
		}
		seen[id] = true
		path := filepath.Join(dir, id+".json")
		if info, err := os.Stat(path); err != nil || info.ModTime().Before(since) {
			continue
		}
		var d subagents.Dispatch
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &d) == nil {
			out = append(out, d)
		}
	}
	if os.MkdirAll(filepath.Dir(mark), 0o700) == nil {
		_ = os.WriteFile(mark, nil, 0o600)
		_ = os.Chtimes(mark, now, now)
	}
	return out
}

// markOnce creates path once; the notice for a record is sent by whichever event creates it.
func markOnce(path string) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// strandedNote is the hand-over the main session finishes from: what ran, where, what it changed and where it stopped.
func strandedNote(d subagents.Dispatch) string {
	var b strings.Builder
	what := "was lost with no session to resume"
	if d.SessionID != "" {
		what = "was lost and its takeover did not start"
	}
	if d.Trace.TakeoverOf != "" {
		what = fmt.Sprintf("is the takeover of %s and ended %s", d.Trace.TakeoverOf, d.Status)
	}
	fmt.Fprintf(&b, "Dispatch %s (%s) %s. Finish this task in the main session (owner, 2026-12-13).", d.ID,
		d.Description, what)
	changed := "none"
	if len(d.Changed) > 0 {
		changed = strings.Join(d.Changed, ", ")
	}
	fmt.Fprintf(&b, "\n  workdir: %s; lane: %s; changed: %s", d.CWD, d.Trace.Lane, changed)
	if tail := strings.TrimSpace(d.PartialOutput); tail != "" {
		if len(tail) > strandedTail {
			tail = "…" + tail[len(tail)-strandedTail:]
		}
		fmt.Fprintf(&b, "\n  stopped at: %s", strings.Join(strings.Fields(tail), " "))
	}
	fmt.Fprintf(&b, "\n  details: `claude-code agents result %s`", d.ID)
	return b.String()
}
