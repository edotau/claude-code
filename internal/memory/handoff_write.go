package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// HandoffBriefRows is how many work rows the resume view shows; the JSON keeps every row (plan D2).
const HandoffBriefRows = 15

// handoffReportPath is where the update worker's model leaves its typed report for the handoff at mdPath.
func handoffReportPath(mdPath string) string {
	return strings.TrimSuffix(mdPath, ".md") + ".report.json"
}

// handoffJSONPath is the stored typed handoff beside its rendered mdPath.
func handoffJSONPath(mdPath string) string { return strings.TrimSuffix(mdPath, ".md") + ".json" }

// errBadHandoff marks a report or merge that can never be stored; any other store error is retryable.
var errBadHandoff = errors.New("bad handoff")

// handoffLockPath serializes load-merge-write for every session sharing the handoff file's eight-character id.
func handoffLockPath(sessionID string) string {
	return filepath.Join(paths.MemoryStateDir(), "handoff-store-"+compactID(sessionID))
}

// foldHandoffReport merges the worker's report into the session's handoff and renders mdPath; no report is a no-op.
// A bad report is removed so the next run never folds it; a failed write keeps it for the retry.
func foldHandoffReport(sessionID, mdPath string) error {
	report := handoffReportPath(mdPath)
	b, err := os.ReadFile(report)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var next Handoff
	if err := json.Unmarshal(b, &next); err != nil {
		_ = os.Remove(report)
		return fmt.Errorf("%w: %s: %w", errBadHandoff, filepath.Base(report), err)
	}
	var started time.Time // when the worker began: the run marker is stamped then and lives until the fold is done
	if fi, err := os.Stat(handoffRunMarker(sessionID)); err == nil {
		started = fi.ModTime()
	}
	if _, err := storeHandoff(sessionID, mdPath, next, started); err != nil {
		if errors.Is(err, errBadHandoff) {
			_ = os.Remove(report)
		}
		return err
	}
	return os.Remove(report)
}

// WriteSessionHandoff merges next into sessionID's stored handoff and writes today's JSON and markdown; it returns the markdown path.
func WriteSessionHandoff(sessionID string, next Handoff, now time.Time) (Handoff, string, error) {
	if sessionID == "" {
		return Handoff{}, "", errors.New("handoff: session id is empty")
	}
	mdPath := stewardHandoffPath(sessionID, now)
	merged, err := storeHandoff(sessionID, mdPath, next, time.Time{})
	return merged, mdPath, err
}

// storeHandoff validates the merge of next into the stored handoff, then writes the JSON source and its markdown,
// all under the session's lock; it refuses a destination another session (same eight-character id) owns.
func storeHandoff(sessionID, mdPath string, next Handoff, basedAt time.Time) (merged Handoff, err error) {
	err = paths.WithFileLock(handoffLockPath(sessionID), func() error {
		if err := checkHandoffOwner(sessionID, mdPath); err != nil {
			return err
		}
		old, newest, err := LoadHandoff(sessionID)
		if err != nil {
			return err
		}
		next.Session = sessionID
		// A report for an earlier day, or begun before the newest snapshot was written, adds history only.
		if handoffJSONPath(mdPath) < newest || writtenAfter(newest, basedAt) {
			next = Handoff{Session: sessionID, WorkDone: next.WorkDone} // not its files, status or next: newer ones stand
		}
		merged = MergeHandoff(old, next)
		if err := merged.Validate(); err != nil {
			return fmt.Errorf("%w: %w", errBadHandoff, err)
		}
		data, err := json.MarshalIndent(merged, "", "  ")
		if err != nil {
			return err
		}
		md := []byte(handoffIdentity(sessionID) + "\n" + merged.Markdown())
		// An earlier day's report also updates the newest snapshot, the one LoadHandoff reads next; each as a pair.
		for _, jsonPath := range slices.Compact([]string{handoffJSONPath(mdPath), max(handoffJSONPath(mdPath), newest)}) {
			if err := paths.AtomicWrite(jsonPath, append(data, '\n'), 0o600); err != nil {
				return err
			}
			if err := paths.AtomicWrite(strings.TrimSuffix(jsonPath, ".json")+".md", md, 0o600); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Handoff{}, err
	}
	return merged, nil
}

// writtenAfter reports whether path was last written after t; a zero t (a direct write) or a missing path is never.
func writtenAfter(path string, t time.Time) bool {
	fi, err := os.Stat(path)
	return err == nil && !t.IsZero() && fi.ModTime().After(t)
}

// checkHandoffOwner fails when mdPath or its JSON already belongs to another session sharing the compact id.
func checkHandoffOwner(sessionID, mdPath string) error {
	if _, err := os.Stat(mdPath); err == nil && !handoffOwned(mdPath, sessionID) {
		return fmt.Errorf("%s: owned by another session", filepath.Base(mdPath))
	}
	b, err := os.ReadFile(handoffJSONPath(mdPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var h Handoff
	if json.Unmarshal(b, &h) == nil && h.Session != "" && h.Session != sessionID {
		return fmt.Errorf("%s: owned by session %s", filepath.Base(handoffJSONPath(mdPath)), h.Session)
	}
	return nil
}

// LoadHandoff reads sessionID's newest stored typed handoff and its path; a session with none yields zero values.
func LoadHandoff(sessionID string) (Handoff, string, error) {
	dir, suffix := filepath.Dir(paths.MemorySub("handoffs", "x")), "-session-"+compactID(sessionID)+".json"
	entries, err := os.ReadDir(dir) // not Glob: a bank path holding [ or * would be read as a pattern
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Handoff{}, "", err
	}
	var stored []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			stored = append(stored, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(stored) // names lead with the date, so the last one is the newest
	for _, p := range slices.Backward(stored) {
		b, err := os.ReadFile(p)
		if err != nil {
			return Handoff{}, "", err
		}
		var h Handoff
		if err := json.Unmarshal(b, &h); err != nil {
			return Handoff{}, "", fmt.Errorf("%s: %w", filepath.Base(p), err)
		}
		if h.Session == sessionID { // the file name holds only eight id characters
			return h, p, nil
		}
	}
	return Handoff{}, "", nil
}

// HandbackDelta is a leaf's typed return as a handoff delta: one finished work row and the files it changed, at commit.
func HandbackDelta(hb wire.Handback, commit string, at time.Time) Handoff {
	delta := Handoff{WorkDone: []HandoffWork{{What: strings.Join(strings.Fields(hb.Summary), " "), Commit: commit, At: at.UTC().Format(time.RFC3339)}}}
	for _, c := range hb.Changes {
		if !slices.ContainsFunc(delta.Files, func(f HandoffFile) bool { return f.Path == c.File }) {
			delta.Files = append(delta.Files, HandoffFile{Path: c.File, Rev: commit})
		}
	}
	return delta
}
