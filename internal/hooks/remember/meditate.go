package remember

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// meditateFile records the last periodic pass under <StateDir>/memory.
const meditateFile = "meditate.json"

// meditateClaimFactor times MeditateTimeout is how long a started pass holds off other sessions.
const meditateClaimFactor = 10

// meditateState is the meditate.json body.
type meditateState struct {
	LastRun    time.Time `json:"last_run"`
	Started    time.Time `json:"started,omitzero"`
	Scanned    int       `json:"scanned"`
	Changed    int       `json:"changed"`
	Rewrote    bool      `json:"rewrote_index"`
	StaleLinks int       `json:"stale_links"`
	Rotated    int       `json:"rotated,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// meditateReport is what one pass found.
type meditateReport struct {
	stats   bank.ReindexStats
	wrote   bool
	stale   int
	rotated int
}

// readMeditate loads meditate.json; ok is false when it is missing or unreadable.
func (h *handler) readMeditate() (meditateState, bool) {
	var st meditateState
	raw, err := os.ReadFile(h.memState(meditateFile))
	if err != nil || json.Unmarshal(raw, &st) != nil {
		return meditateState{}, false
	}
	return st, true
}

// writeMeditate replaces meditate.json atomically.
func (h *handler) writeMeditate(st meditateState) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(h.memState(meditateFile), append(raw, '\n'), 0o644)
}

// meditateDue reports an overdue pass that no other session has recently started.
func (h *handler) meditateDue(st meditateState, ok bool) bool {
	now := h.opts.Now()
	if !ok {
		return true
	}
	if st.Started.After(st.LastRun) && now.Sub(st.Started) < meditateClaimFactor*h.opts.MeditateTimeout {
		return false
	}
	return now.Sub(st.LastRun) >= h.opts.MeditateEvery
}

// meditate runs an overdue bounded pass (reindex, MEMORY.md, stale report); failures are recorded, never blocking.
func (h *handler) meditate(ctx context.Context, in event.HookInput) (string, error) {
	st, ok := h.readMeditate()
	if !h.meditateDue(st, ok) {
		return "", nil
	}
	st.Started = h.opts.Now().UTC()
	if err := h.writeMeditate(st); err != nil {
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, h.opts.MeditateTimeout)
	defer cancel()
	root, _ := repoOf(in.CWD)
	rep, runErr := h.meditatePass(runCtx, root)
	st.LastRun, st.Error = h.opts.Now().UTC(), ""
	st.Scanned, st.Changed, st.Rewrote, st.StaleLinks, st.Rotated = rep.stats.Scanned, rep.stats.Changed, rep.wrote, rep.stale, rep.rotated
	if runErr != nil {
		st.Error = runErr.Error()
	}
	if err := h.writeMeditate(st); err != nil {
		return "", err
	}
	if runErr != nil {
		return "memory meditate failed: " + st.Error, runErr
	}
	msg := fmt.Sprintf("memory meditate: %d notes scanned, %d changed", rep.stats.Scanned, rep.stats.Changed)
	if rep.rotated > 0 {
		msg += fmt.Sprintf(", %d rotated", rep.rotated)
	}
	if rep.wrote {
		msg += ", MEMORY.md regenerated"
	}
	if rep.stale > 0 {
		msg += fmt.Sprintf(", %d stale links (report only: `claude-code memory stale`)", rep.stale)
	}
	return msg, nil
}

// meditatePass rotates aged handoffs/history, reindexes, rewrites MEMORY.md, and checks repo-scoped citations.
func (h *handler) meditatePass(ctx context.Context, root string) (rep meditateReport, err error) {
	if rot, rotErr := bank.RotateBank(h.opts.MemoryDir, h.opts.Now().UTC(), bank.RotateOptions{DryRun: false}); rotErr == nil {
		rep.rotated = rot.HandoffsRotated + rot.HistorySectionsRotated
	}
	store, err := bank.Open(ctx, h.opts.MemoryDir, h.opts.DBPath)
	if err != nil {
		return rep, err
	}
	defer closeStore(store, &err)
	store.SetSemroute(h.semanticTable())
	if rep.stats, err = store.Reindex(ctx); err != nil {
		return rep, err
	}
	if rep.wrote, err = store.WriteIndex(ctx, h.opts.IndexRows); err != nil {
		return rep, err
	}
	stale, err := store.MarkStale(ctx, h.opts.Resolver, root)
	rep.stale = len(stale)
	return rep, err
}
