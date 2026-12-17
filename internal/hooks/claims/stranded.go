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
	for _, d := range h.changedRecords(dir, in.SessionID, filepath.Join(h.stateDir, "claims", "stranded-"+in.SessionID)) {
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
func (h *handler) changedRecords(dir, owner, mark string) []subagents.Dispatch {
	ownerIndex := filepath.Join(dir, subagents.OwnerIndexDir, owner+".ids")
	ownerInfo, err := os.Stat(ownerIndex)
	if err != nil {
		return nil
	}
	now := time.Now()
	since := now.Add(-strandedWindow)
	last, markErr := os.Stat(mark)
	if markErr == nil && !last.ModTime().After(now) {
		since = last.ModTime().Add(-strandedGrace)
		folder, ferr := os.Stat(dir)
		if (ferr != nil || !folder.ModTime().After(last.ModTime())) && !ownerInfo.ModTime().After(last.ModTime()) {
			return nil
		}
	}
	out := h.scanOwnerDispatches(dir, ownerIndex, ownerInfo, since)
	touchStrandedMark(mark, now, markErr == nil)
	return out
}

func (h *handler) scanOwnerDispatches(dir, ownerIndex string, ownerInfo os.FileInfo, since time.Time) []subagents.Dispatch {
	var out []subagents.Dispatch
	for _, id := range h.loadOwnerIDs(ownerIndex, ownerInfo) {
		path := filepath.Join(dir, id+".json")
		h.mu.Lock()
		prev, known := h.dispatchModNS[path]
		h.mu.Unlock()
		if known && prev == 0 {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || info.ModTime().Before(since) || (known && prev == info.ModTime().UnixNano()) {
			continue
		}
		var d subagents.Dispatch
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &d) == nil {
			stamp := info.ModTime().UnixNano()
			if d.Status.Terminal() && d.Status != status.DispatchLost {
				stamp = 0
			}
			h.recordDispatchMod(path, stamp)
			out = append(out, d)
		}
	}
	return out
}

func (h *handler) loadOwnerIDs(ownerIndex string, info os.FileInfo) []string {
	key := fmt.Sprintf("%s:%d:%d", ownerIndex, info.Size(), info.ModTime().UnixNano())
	h.mu.Lock()
	if h.ownerIdxKey == key {
		ids := h.ownerIdxIDs
		h.mu.Unlock()
		return ids
	}
	h.mu.Unlock()
	raw, err := os.ReadFile(ownerIndex)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	for id := range strings.SplitSeq(string(raw), "\n") {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	h.mu.Lock()
	h.ownerIdxKey, h.ownerIdxIDs = key, ids
	h.mu.Unlock()
	return ids
}

// A zero stamp retires immutable terminal records; lost records can still receive a takeover failure marker.
func (h *handler) recordDispatchMod(path string, modNS int64) {
	h.mu.Lock()
	if h.dispatchModNS == nil || len(h.dispatchModNS) >= 4096 {
		h.dispatchModNS = make(map[string]int64, 8)
	}
	h.dispatchModNS[path] = modNS
	h.mu.Unlock()
}

func touchStrandedMark(mark string, now time.Time, exists bool) {
	if exists && os.Chtimes(mark, now, now) == nil {
		return
	}
	if os.MkdirAll(filepath.Dir(mark), 0o700) == nil {
		_ = os.WriteFile(mark, nil, 0o600)
		_ = os.Chtimes(mark, now, now)
	}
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
