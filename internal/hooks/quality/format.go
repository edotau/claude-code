package quality

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// queued is one edited-file row; JSON keeps a path with a newline or an edge space intact.
type queued struct {
	Schema int    `json:"schema"`
	Path   string `json:"path"`
}

const (
	queueSchema = 1
	rowExt      = ".json"
	takenMark   = ".taken-"
	staleClaim  = 60 * time.Second // a claim this old belongs to a Stop that was cut off
	stopReserve = 3 * time.Second  // proc.Run's 2 s group cleanup and row settling fit before stopBudget
)

func (h *handler) queueDir(session string) string {
	return filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".q")
}

// enqueue writes the path's one row file whole: a path has one row, so the rename that claims it is exclusive per path.
func (h *handler) enqueue(session, file string) error {
	row, err := json.Marshal(queued{Schema: queueSchema, Path: file})
	if err != nil {
		return err
	}
	dir := h.queueDir(session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(file))
	return fsx.WriteAtomicNoSync(filepath.Join(dir, hex.EncodeToString(sum[:8])+rowExt), row, 0o644)
}

// claim is one row this Stop owns: taken is its current name, row the queued name it returns to.
type claim struct {
	taken string
	row   string
}

// queue is what one Stop claimed: rows grouped by path in first-seen order, and the problems to report.
type queue struct {
	paths []string
	rows  map[string][]claim
	lines []string
}

// claimRows renames each queued row and each stale claim to this process's name; the rename that wins owns the row.
func claimRows(dir string) queue {
	q := queue{rows: map[string][]claim{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			q.lines = append(q.lines, "could not read queue "+dir+": "+err.Error())
		}
		return q
	}
	mine := takenMark + strconv.Itoa(os.Getpid())
	held := claimedBases(entries)
	for _, e := range entries {
		base, ok := claimable(e)
		queued := strings.HasSuffix(e.Name(), rowExt)
		if !ok || (queued && held[base]) {
			continue // a path with a claim, live or stale, belongs to the Stop that holds or adopts that claim
		}
		c := claim{taken: filepath.Join(dir, base+mine), row: filepath.Join(dir, base+rowExt)}
		if !q.take(filepath.Join(dir, e.Name()), c) {
			continue
		}
		q.load(c)
		if !queued { // adopting a stale claim also takes the row written since, so one Stop owns the path
			again := claim{taken: c.taken + "-row", row: c.row}
			if _, err := os.Lstat(c.row); err == nil && q.take(c.row, again) {
				q.load(again)
			}
		}
	}
	return q
}

// claimedBases are the row names under a claim, live or stale: only the claim's holder or adopter takes their rows.
func claimedBases(entries []os.DirEntry) map[string]bool {
	held := map[string]bool{}
	for _, e := range entries {
		if base, _, ok := strings.Cut(e.Name(), takenMark); ok {
			held[base] = true
		}
	}
	return held
}

// claimable returns a row's base name when it is queued, or claimed by a Stop older than staleClaim.
func claimable(e os.DirEntry) (string, bool) {
	name := e.Name()
	if strings.HasPrefix(name, ".") || e.IsDir() {
		return "", false // a WriteAtomic staging file or a stray directory
	}
	if base, ok := strings.CutSuffix(name, rowExt); ok {
		return base, true
	}
	base, _, ok := strings.Cut(name, takenMark)
	if !ok {
		return "", false
	}
	info, err := e.Info()
	return base, err == nil && time.Since(info.ModTime()) > staleClaim
}

// take renames from onto c.taken and stamps it now, so no other Stop counts this claim as stale.
func (q *queue) take(from string, c claim) bool {
	if err := os.Rename(from, c.taken); err != nil {
		if !os.IsNotExist(err) {
			q.lines = append(q.lines, "could not claim queue row "+from+": "+err.Error())
		}
		return false // another Stop won the row
	}
	now := time.Now()
	if err := os.Chtimes(c.taken, now, now); err != nil {
		if !os.IsNotExist(err) {
			q.lines = append(q.lines, "could not claim queue row "+from+": "+err.Error())
		}
		return false // adopted by another Stop between the rename and the stamp
	}
	return true
}

// load decodes a claimed row; one it cannot read or decode goes back under its queued name and is reported.
func (q *queue) load(c claim) {
	var row queued
	data, err := os.ReadFile(c.taken)
	if err == nil {
		err = json.Unmarshal(data, &row)
	}
	if err == nil && (row.Schema != queueSchema || row.Path == "") {
		err = fmt.Errorf("schema %d, path %q", row.Schema, row.Path)
	}
	if err != nil {
		q.lines = append(q.lines, "unreadable queue row "+c.row+" left in place: "+err.Error())
		q.release(c, true)
		return
	}
	if _, seen := q.rows[row.Path]; !seen {
		q.paths = append(q.paths, row.Path)
	}
	q.rows[row.Path] = append(q.rows[row.Path], c)
}

// release removes a settled row, or with keep puts it back in the queue; a failure is reported.
func (q *queue) release(c claim, keep bool) {
	var err error
	if keep {
		err = os.Rename(c.taken, c.row)
	} else if err = os.Remove(c.taken); os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		q.lines = append(q.lines, "could not settle queue row "+c.taken+": "+err.Error())
	}
}

// migrateList moves the rows of a list file written by the previous build into row files, then deletes it.
func (h *handler) migrateList(session string) []string {
	list := filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".files")
	data, err := os.ReadFile(list)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return []string{"could not read old queue " + list + ": " + err.Error()}
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var row queued
		if json.Unmarshal(line, &row) != nil || row.Schema != queueSchema || row.Path == "" {
			continue
		}
		if err := h.enqueue(session, row.Path); err != nil {
			return []string{"could not move old queue " + list + ": " + err.Error()}
		}
	}
	if err := os.Remove(list); err != nil && !os.IsNotExist(err) {
		return []string{"could not remove old queue " + list + ": " + err.Error()}
	}
	return nil
}

// formatContext ends stopReserve before the Stop budget, so rows settle and the message returns inside it.
func formatContext(ctx context.Context) (context.Context, context.CancelFunc) {
	end := time.Now().Add(stopBudget - stopReserve)
	if dl, ok := ctx.Deadline(); ok && dl.Add(-stopReserve).Before(end) {
		end = dl.Add(-stopReserve)
	}
	return context.WithDeadline(ctx, end)
}

// formatStop formats any files queued during the session, keeps deadline/locked ones and reports the rest.
func (h *handler) formatStop(ctx context.Context, in event.HookInput, allow event.HookDecision) (event.HookDecision, error) {
	lines := h.migrateList(in.SessionID)
	q := claimRows(h.queueDir(in.SessionID))
	if len(q.paths) > 0 {
		fctx, cancel := formatContext(ctx)
		defer cancel()
		q.format(fctx)
	}
	lines = append(lines, q.lines...)
	lines = append(lines, h.drainSurfaceReminders(in.SessionID)...)
	lines = append(lines, h.drainDocSweepStop(ctx, in.SessionID)...)
	if len(lines) == 0 {
		return allow, nil
	}
	allow.Action = event.ActionNotify
	allow.SystemMessage = "quality: " + strings.Join(lines, "; ")
	return allow, nil
}

// format runs the shared analyzer formatters once per claimed path and settles every row of that path the same way.
func (q *queue) format(ctx context.Context) {
	done := analyze.FormatFiles(ctx, q.paths)
	keep := make(map[string]bool, len(done.Pending))
	for _, f := range done.Pending {
		keep[f] = true
	}
	for _, f := range done.Formatted {
		q.lines = append(q.lines, "formatted "+f)
	}
	for _, failure := range done.Failures {
		q.lines = append(q.lines, "could not format "+failure)
	}
	for _, f := range q.paths {
		for _, c := range q.rows[f] {
			q.release(c, keep[f])
		}
	}
}
