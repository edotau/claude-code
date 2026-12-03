package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

const (
	DefaultMaxDispatchChildren = 8
	DefaultMaxTreeTokens       = 20_000_000
	maxDispatchChildrenEnv     = "HARNESS_" + "DISPATCH_MAX_CHILDREN"
	maxTreeTokensEnv           = "HARNESS_" + "DISPATCH_MAX_TREE_TOKENS"
)

var dispatchChildrenLockWait = 250 * time.Millisecond

// dispatchLimit is the tighter of the overlay's cap and the env's (a top of tree only: children never inherit it).
func dispatchLimit(ctx context.Context, key string, fallback int) int {
	o, _ := agentconfig.LoadOverlayContext(ctx, "", nil)
	var ov, env *int
	if n := o.Limit(key, -1); n >= 0 {
		ov = &n
	}
	if n, err := strconv.Atoi(proc.Value(ctx, key)); err == nil && n >= 0 {
		env = &n
	}
	switch {
	case ov == nil && env == nil:
		return fallback
	case ov == nil:
		return *env
	case env == nil:
		return *ov
	}
	if *ov == 0 || *env > 0 && *env < *ov {
		return *env
	}
	return *ov
}

// ErrTreeBudget marks a nested dispatch refused because its tree spent its token budget.
var ErrTreeBudget = errors.New("dispatch tree budget")

func claimLimitedRecord(ctx context.Context, name string, rec Record) (Record, error) {
	if rec.Parent == "" {
		return claimRecord(rec), nil
	}
	if max := dispatchLimit(ctx, maxTreeTokensEnv, DefaultMaxTreeTokens); max > 0 {
		root, spent, unknown := dispatchTreeUsage(rec.Parent)
		if spent >= max {
			return Record{}, &retry.Error{Kind: retry.KindFatal, Terminal: true, Agent: name, Budget: retry.BudgetTokens,
				Err: fmt.Errorf("%w %d tokens spent under root %s (%d counted; %d records without usage); set %s (0 = no cap)", ErrTreeBudget, max, root, spent, unknown, maxTreeTokensEnv)}
		}
	}
	max := dispatchLimit(ctx, maxDispatchChildrenEnv, DefaultMaxDispatchChildren)
	if max == 0 {
		return claimRecord(rec), nil
	}
	ran := false
	_ = ensureDispatchDir() // the lock would create it 0755; a failure surfaces as the fail-open below
	err := paths.WithFileLockWithin(filepath.Join(paths.DispatchDir(), ".children"),
		dispatchChildrenLockWait, func() error {
			ran = true
			count := liveDispatchChildren(paths.DispatchDir(), rec.Parent)
			if count >= max {
				return &retry.Error{Kind: retry.KindFatal, Terminal: true, Agent: name,
					Err: fmt.Errorf("dispatch width %d reached for parent %s (%d running); wait for one to finish or set %s (0 = no cap)", max, rec.Parent, count, maxDispatchChildrenEnv)}
			}
			rec = claimRecord(rec)
			return nil
		})
	if !ran { // Lock failures must never stall dispatch.
		return claimRecord(rec), nil
	}
	return rec, err
}

// childIndexFile caches each record's admission fields; not *.json, so record listings never see it.
const childIndexFile = ".children.idx"

// childEntry is one record's admission fields, valid while its mtime and size are unchanged.
type childEntry struct {
	Mod    int64     `json:"m"`
	Size   int64     `json:"s"`
	Parent string    `json:"p,omitempty"`
	Status string    `json:"st,omitempty"`
	PID    int       `json:"pid,omitempty"`
	Time   time.Time `json:"t,omitzero"`
}

// liveDispatchChildren counts parent's live children, reopening only records whose mtime or size changed.
func liveDispatchChildren(dir, parent string) int {
	old := readChildIndex(dir)
	names, _ := recordNames(dir) // Unreadable records fail open, like dispatch history.
	next := make(map[string]childEntry, len(names))
	changed := len(old) != len(names)
	count := 0
	for _, n := range names {
		key := strings.TrimSuffix(n, ".json") // short keys keep the multi-MB index small to decode
		e, _, ok := pidEntry(filepath.Join(dir, n), old[key], nil)
		if !ok {
			changed = true
			continue
		}
		changed = changed || e != old[key]
		next[key] = e
		if e.Parent == parent && inflight.DispatchAlive(e.Status, e.PID, e.Time) {
			count++
		}
	}
	if changed {
		if b, err := json.Marshal(next); err == nil {
			_ = paths.AtomicWriteNoSync(filepath.Join(dir, childIndexFile), b, 0o600) // a cache: a failed write only costs the next scan a reread
		}
	}
	return count
}

func dispatchTreeUsage(parent string) (string, int, int) {
	root := parent
	seen := map[string]bool{}
	for !seen[root] {
		seen[root] = true
		rec, err := LoadRecord(root)
		if err != nil || rec.Parent == "" {
			break
		}
		root = rec.Parent
	}
	var records []Record
	_ = eachRecent(paths.DispatchDir(), "", func(rec Record) bool { // Missing history cannot supply usage.
		records = append(records, rec)
		return rec.ID != root
	})
	members := map[string]bool{root: true}
	spent, unknown := 0, 0
	for _, rec := range slices.Backward(records) {
		if !members[rec.ID] && !members[rec.Parent] {
			continue
		}
		members[rec.ID] = true
		if rec.Usage == nil {
			unknown++
			continue
		}
		spent += rec.Usage.Total()
	}
	return root, spent, unknown
}

// AllRecords is RecentRecords' n for "every record": the log itself is capped by the dispatch keep.
const AllRecords = 1 << 20

// LostError opens the error text of a dispatch whose process vanished.
const LostError = "lost: process gone"

// processGone: a recorded pid that is dead, or alive with another start time (reused); no pid or start fails closed.
func (r Record) processGone() bool {
	if r.Status != "running" || r.PID <= 0 {
		return false
	}
	return !identityLive(r.PID, r.PIDStart)
}

// reapLost marks a dead running record as lost under its lock.
func reapLost(r Record) Record {
	if !r.processGone() {
		return r
	}
	cur, _, err := updateRecord(r.ID, func(c Record) (Record, bool) {
		if !c.processGone() {
			return c, false
		}
		c.Status, c.Error = "lost", LostError+c.LostProcessDetail()
		if c.PPID > 0 {
			if rc := proc.ExitReceipt(paths.MemoryStateDir(), c.PPID); rc != "" {
				c.Error += "; worker " + rc
			}
		}
		return c, true
	})
	if err != nil {
		return r
	}
	return cur
}

// RecentRecords returns up to n records, newest first; an unreadable dispatch dir lists none.
func RecentRecords(n int) []Record {
	out, _ := ReadRecent(n)
	return out
}

// ReadRecent is RecentRecords that also returns an unreadable dispatch dir's error.
func ReadRecent(n int) ([]Record, error) {
	recs, err := ReadRecentWith(n, "")
	for i, r := range recs {
		recs[i] = reapLost(r)
	}
	return recs, err
}

// RecordsSince is RecentRecords(AllRecords) without files last written before since (never opened); callers check Time.
func RecordsSince(since time.Time) []Record {
	recs, _ := readAllRecent(paths.DispatchDir(), "", since)
	for i, r := range recs {
		recs[i] = reapLost(r)
	}
	return recs
}

// ReadRecentWith is ReadRecent over the records whose file bytes hold needle (see eachRecent).
func ReadRecentWith(n int, needle string) ([]Record, error) {
	if n < 1 {
		return nil, nil
	}
	if n == AllRecords {
		return readAllRecent(paths.DispatchDir(), needle, time.Time{})
	}
	var out []Record
	err := eachRecent(paths.DispatchDir(), needle, func(r Record) bool {
		out = append(out, r)
		return len(out) < n
	})
	return out, err
}

// RunningRecent returns up to n running records newest first, using the active sidecar index when synced.
func RunningRecent(n int) ([]Record, error) {
	if n < 1 {
		return nil, nil
	}
	dir := paths.DispatchDir()
	if recs, ok := readActiveRecent(dir, n); ok {
		return recs, nil
	}
	if recs, ok := readActiveDelta(dir, n); ok {
		return recs, nil
	}
	var before os.FileInfo
	gen := activeGen.Load()
	if activeDirReady(dir) {
		before, _ = os.Stat(dir)
	}
	names, err := recordNames(dir)
	if err != nil {
		return nil, err
	}
	recs, complete := readNamesComplete(dir, names, inflight.RunningToken)
	var out []Record
	for _, r := range recs {
		if r.Status == "running" {
			out = append(out, r)
		}
	}
	if complete {
		seedActive(dir, out, before, gen)
	}
	if len(out) > n {
		out = out[:n]
	}
	return out, nil
}

const activeIndexedFile = ".indexed"

func indexedPath(dir string) string { return filepath.Join(activeDir(dir), activeIndexedFile) }

func indexedExists(dir string) bool {
	_, err := os.Stat(indexedPath(dir))
	return err == nil
}

func activeDirReady(dir string) bool {
	_, lockErr := os.Stat(filepath.Join(dir, "active.lock"))
	_, dirErr := os.Stat(activeDir(dir))
	return lockErr == nil && dirErr == nil
}

// activeIndexValid reports whether .indexed exists and covers dir (coarse 1s mtimes wait past RacyWindow).
func activeIndexValid(dir string) bool {
	sfi, err := os.Stat(indexedPath(dir))
	if err != nil {
		return false
	}
	dfi, err := os.Stat(dir)
	if err != nil || dfi.ModTime().After(sfi.ModTime()) {
		return false
	}
	return dfi.ModTime().Nanosecond() != 0 || time.Since(dfi.ModTime()) > paths.RacyWindow
}

// settledOld reports whether fi's mtime and ctime are both older than now-RacyWindow.
func settledOld(fi os.FileInfo) bool {
	ctime, ok := paths.StatCTime(fi)
	return ok && max(fi.ModTime().UnixNano(), ctime) < time.Now().Add(-paths.RacyWindow).UnixNano()
}

// dropActiveIndexed removes the sentinel so readers fall back to a full scan instead of a false negative.
func dropActiveIndexed(dir string) { _ = os.Remove(indexedPath(dir)) }

// certifyLoneRecord creates .indexed only when dir holds at most id itself and stayed still during the check.
func certifyLoneRecord(dir, id string, running bool) {
	before, err := os.Stat(dir)
	if err != nil {
		return
	}
	gen := activeGen.Load()
	names, err := recordNames(dir)
	if err != nil {
		return
	}
	solo := (len(names) == 0 && !running) || (len(names) == 1 && names[0] == id+".json")
	if !solo || !snapHeld(dir, before, gen) {
		return
	}
	certifyAt(dir, before.ModTime())
}

// certifyAt stamps .indexed with mark (never advancing past a verified dir snapshot mtime or an unsettled 1s tick).
func certifyAt(dir string, mark time.Time) {
	if mark.After(time.Now()) || (mark.Nanosecond() == 0 && time.Since(mark) <= paths.RacyWindow) {
		return
	}
	idx := indexedPath(dir)
	if indexedExists(dir) { // truncating an existing .indexed would expose mtime=now to lock-free readers
		if os.Chtimes(idx, mark, mark) != nil {
			_ = os.Remove(idx)
		}
		return
	}
	tmp, err := os.CreateTemp(activeDir(dir), ".indexed-*") // in active/, not dir: creating it must not advance dir's mtime
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil || os.Chtimes(tmpPath, mark, mark) != nil || os.Rename(tmpPath, idx) != nil {
		_ = os.Remove(tmpPath)
	}
}

// readActiveRecent reads up to n running records from activeDir(dir), unlinking stale markers lazily.
func readActiveRecent(dir string, n int) ([]Record, bool) {
	if !activeIndexValid(dir) {
		return nil, false
	}
	return readActiveMarkers(dir, n)
}

// readActiveMarkers reads up to n running records named by activeDir(dir), unlinking stale markers lazily.
func readActiveMarkers(dir string, n int) ([]Record, bool) {
	names, err := recordNames(activeDir(dir))
	if err != nil {
		return nil, false
	}
	var out []Record
	var buf []byte
	for _, name := range slices.Backward(names) {
		var b []byte
		var rerr error
		b, buf, rerr = readInto(filepath.Join(dir, name), buf)
		if rerr != nil {
			if errors.Is(rerr, fs.ErrNotExist) {
				_ = os.Remove(filepath.Join(activeDir(dir), name))
			}
			continue
		}
		r, derr := decodeRecord(b)
		if derr != nil {
			continue
		}
		if r.Status != "running" {
			_ = os.Remove(filepath.Join(activeDir(dir), name))
			continue
		}
		out = append(out, r)
		if len(out) >= n {
			break
		}
	}
	return out, true
}

// readActiveDelta refreshes active/ by opening only records changed since .indexed - RacyWindow (mtime or ctime).
func readActiveDelta(dir string, n int) ([]Record, bool) {
	sfi, err := os.Stat(indexedPath(dir))
	if err != nil {
		return nil, false
	}
	if _, ok := paths.StatCTime(sfi); !ok || !activeDirReady(dir) {
		return nil, false
	}
	before, err := os.Stat(dir)
	if err != nil {
		return nil, false
	}
	gen := activeGen.Load()
	active, ok := readActiveMarkers(dir, AllRecords)
	if !ok {
		return nil, false
	}
	cutoff := min(sfi.ModTime().UnixNano(), time.Now().UnixNano()) - paths.RacyWindow.Nanoseconds()
	recent, stopped, ok := readChangedRunning(dir, cutoff, active)
	if !ok {
		return nil, false
	}
	merged := mergeRunningRecords(active, recent, stopped)
	advanceActiveDelta(dir, recent, stopped, before, gen)
	if len(merged) > n {
		merged = merged[:n]
	}
	return merged, true
}

// deltaHit is one record's outcome in readChangedRunning.
type deltaHit struct {
	rec     *Record
	stopped string
	failed  bool
}

// readChangedRunning opens only *.json records in dir whose mtime or kernel ctime is at or after cutoff.
func readChangedRunning(dir string, cutoff int64, active []Record) ([]Record, map[string]bool, bool) {
	names, err := recordNames(dir)
	if err != nil {
		return nil, nil, false
	}
	probe := []byte(inflight.RunningToken)
	settled := settledScan(dir, inflight.RunningToken)
	defer settled.Done()
	hits, _ := parallel.Map(context.Background(), names, 8, func(_ context.Context, name string) (deltaHit, error) {
		return scanChangedRecord(dir, name, cutoff, probe, settled), nil
	})
	var out []Record
	var stopped map[string]bool
	markStopped := func(id string) {
		if stopped == nil {
			stopped = map[string]bool{}
		}
		stopped[id] = true
	}
	for _, h := range hits {
		if h.failed {
			return nil, nil, false
		}
		if h.rec != nil {
			out = append(out, *h.rec)
		} else if h.stopped != "" {
			markStopped(h.stopped)
		}
	}
	for _, r := range active { // a record removed between readActiveMarkers and recordNames is no longer running
		if _, found := slices.BinarySearch(names, r.ID+".json"); !found {
			markStopped(r.ID)
		}
	}
	return out, stopped, true
}

// scanChangedRecord checks one record file when its mtime or kernel ctime is at or after cutoff.
func scanChangedRecord(dir, name string, cutoff int64, probe []byte, settled *inflight.Settled) deltaHit {
	p := filepath.Join(dir, name)
	id := strings.TrimSuffix(name, ".json")
	fi, serr := os.Lstat(p)
	if serr != nil {
		if errors.Is(serr, fs.ErrNotExist) {
			return deltaHit{stopped: id}
		}
		return deltaHit{failed: true}
	}
	ctime, ok := paths.StatCTime(fi)
	if !ok {
		return deltaHit{failed: true}
	}
	if max(fi.ModTime().UnixNano(), ctime) < cutoff || settled.Skip(name) {
		return deltaHit{}
	}
	return readChangedRecord(p, id, name, fi, probe, settled)
}

// readChangedRecord reads and classifies one record file that passed the scanChangedRecord time gate.
func readChangedRecord(p, id, name string, fi os.FileInfo, probe []byte, settled *inflight.Settled) deltaHit {
	b, _, rerr := readInto(p, nil)
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			return deltaHit{stopped: id}
		}
		if !errors.Is(rerr, errNotRegular) {
			return deltaHit{failed: true}
		}
		return deltaHit{}
	}
	if !bytes.Contains(b, probe) {
		settled.Note(name)
		return deltaHit{stopped: id}
	}
	r, derr := decodeRecord(b)
	if derr != nil {
		if settledOld(fi) {
			settled.Note(name)
			return deltaHit{}
		}
		return deltaHit{failed: true}
	}
	if r.Status == "running" {
		return deltaHit{rec: &r}
	}
	return deltaHit{stopped: id}
}

// mergeRunningRecords deduplicates recent (fresher) and active running records, excluding stopped, by ID descending.
func mergeRunningRecords(active, recent []Record, stopped map[string]bool) []Record {
	seen := make(map[string]bool, len(active)+len(recent))
	out := make([]Record, 0, len(active)+len(recent))
	for _, r := range recent {
		if !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	for _, r := range active {
		if !seen[r.ID] && !stopped[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b Record) int { return strings.Compare(b.ID, a.ID) })
	return out
}

// advanceActiveDelta syncs markers for recent and stopped ids and advances .indexed to before only if dir stayed still.
func advanceActiveDelta(dir string, recent []Record, stopped map[string]bool, before os.FileInfo, gen uint64) {
	withActiveLock(dir, func() error {
		if activeRebuildHook != nil {
			activeRebuildHook(dir)
		}
		if !indexedExists(dir) || !snapHeld(dir, before, gen) {
			return nil
		}
		_, failed := markerWant(dir, recent)
		if failed || !snapHeld(dir, before, gen) {
			return nil
		}
		if !removeStoppedMarkers(dir, stopped) || !snapHeld(dir, before, gen) {
			return nil
		}
		certifyAt(dir, before.ModTime())
		if !snapHeld(dir, before, gen) {
			dropActiveIndexed(dir)
		}
		return nil
	})
}

// removeStoppedMarkers unlinks markers of stopped ids; false means an unexpected removal failure occurred.
func removeStoppedMarkers(dir string, stopped map[string]bool) bool {
	for id := range stopped {
		if id != "" && filepath.Base(id) == id && id != "." && id != ".." {
			if err := os.Remove(filepath.Join(activeDir(dir), id+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false
			}
		}
	}
	return true
}

// seedActiveIndex reconciles markers from a fresh snapshot taken under the active-index lock.
func seedActiveIndex(dir string) { seedActive(dir, nil, nil, 0) }

// seedActive reconciles markers from a pre-scanned snapshot (when before != nil) or a fresh locked scan.
func seedActive(dir string, running []Record, before os.FileInfo, gen uint64) {
	withActiveLock(dir, func() error {
		if os.MkdirAll(activeDir(dir), 0o700) != nil {
			dropActiveIndexed(dir)
			return nil
		}
		if before == nil {
			var err error
			before, err = os.Stat(dir)
			if err != nil {
				dropActiveIndexed(dir)
				return nil
			}
			gen = activeGen.Load()
			var complete bool
			running, complete = runningNow(dir)
			if !complete {
				dropActiveIndexed(dir)
				return nil
			}
		}
		if !seedActiveLocked(dir, running, before, gen) {
			dropActiveIndexed(dir) // dir changed under the snapshot: keep markers, do not certify
		}
		return nil
	})
}

// activeRebuildHook runs after the locked snapshot and before stale markers are removed (tests interleave a claim).
var activeRebuildHook func(dir string)

// seedActiveLocked writes markers for running and drops the rest; false means dir changed under the snapshot.
func seedActiveLocked(dir string, running []Record, before os.FileInfo, gen uint64) bool {
	want, failed := markerWant(dir, running)
	if activeRebuildHook != nil {
		activeRebuildHook(dir)
	}
	if failed || !snapHeld(dir, before, gen) || !dropStaleMarkers(dir, want) || !snapHeld(dir, before, gen) {
		return false
	}
	certifyAt(dir, before.ModTime())
	return snapHeld(dir, before, gen)
}

// snapHeld reports dir's mtime and the Save/claim generation are unchanged since the snapshot.
func snapHeld(dir string, before os.FileInfo, gen uint64) bool {
	if gen != activeGen.Load() {
		return false
	}
	after, err := os.Stat(dir)
	return err == nil && os.SameFile(before, after) && !after.ModTime().After(before.ModTime())
}

// markerWant writes one marker per running record; failed means a write did not land.
func markerWant(dir string, running []Record) (map[string]bool, bool) {
	want := make(map[string]bool, len(running))
	failed := false
	for _, r := range running {
		if r.Status != "running" || r.ID == "" {
			continue
		}
		name := r.ID + ".json"
		want[name] = true
		if err := os.WriteFile(filepath.Join(activeDir(dir), name), nil, 0o600); err != nil {
			failed = true
		}
	}
	return want, failed
}

// dropStaleMarkers removes active markers not in want and orphaned .indexed-* temp files in one ReadDir pass.
func dropStaleMarkers(dir string, want map[string]bool) bool {
	entries, err := os.ReadDir(activeDir(dir))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".indexed-") {
			_ = os.Remove(filepath.Join(activeDir(dir), name))
			continue
		}
		if !strings.HasSuffix(name, ".json") || want[name] {
			continue
		}
		if err := os.Remove(filepath.Join(activeDir(dir), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// runningNow lists dir's running records under the active-index lock; complete is false on any read/decode failure.
func runningNow(dir string) ([]Record, bool) {
	names, err := recordNames(dir)
	if err != nil {
		return nil, false
	}
	recs, complete := readNamesComplete(dir, names, inflight.RunningToken)
	var running []Record
	for _, r := range recs {
		if r.Status == "running" {
			running = append(running, r)
		}
	}
	return running, complete
}

// ReconcileActive syncs active markers with dir's running records under one lock.
func ReconcileActive(dir string) {
	if dir == "" {
		dir = paths.DispatchDir()
	}
	if _, err := os.Stat(dir); err != nil {
		return
	}
	seedActiveIndex(dir)
}

// jsonToken is s as the record writer encodes it, the bytes any record holding s as a field value must contain.
func jsonToken(s string) string {
	if s == "" {
		return ""
	}
	b, _ := json.Marshal(s) // a string always marshals
	return string(b)
}

// settledScan is the not-running index for a RunningToken scan of dir; any other needle gets none (nil skips nothing).
func settledScan(dir, needle string) *inflight.Settled {
	if needle != inflight.RunningToken {
		return nil
	}
	return inflight.NewSettled(dir)
}

// eachRecent calls fn newest first on each decodable record in dir holding needle (jsonToken, RunningToken, "" = all).
func eachRecent(dir, needle string, fn func(Record) bool) error {
	names, err := recordNames(dir)
	probe := []byte(needle)
	settled := settledScan(dir, needle)
	defer settled.Done()
	var buf []byte // one read buffer for every record
	for _, n := range slices.Backward(names) {
		if settled.Skip(n) {
			continue
		}
		var rerr error
		var b []byte
		b, buf, rerr = readInto(filepath.Join(dir, n), buf)
		if rerr != nil || !bytes.Contains(b, probe) {
			if rerr == nil {
				settled.Note(n)
			}
			continue
		}
		if r, derr := decodeRecord(b); derr == nil && !fn(r) {
			break
		}
	}
	return err
}

// readAllRecent is eachRecent over every record last written at or after since, read concurrently, newest first.
func readAllRecent(dir, needle string, since time.Time) ([]Record, error) {
	names, err := recordNames(dir)
	if !since.IsZero() {
		// a record is written at or after its Time, so an older mtime rules it out without opening it
		names = slices.DeleteFunc(names, func(n string) bool {
			fi, serr := os.Lstat(filepath.Join(dir, n))
			return serr == nil && fi.ModTime().Before(since)
		})
	}
	return readNames(dir, names, needle), err
}

// readNames decodes the named records (oldest first; reversed in place) holding needle concurrently, newest first.
func readNames(dir string, names []string, needle string) []Record {
	recs, _ := readNamesComplete(dir, names, needle)
	return recs
}

// readNamesComplete is readNames plus complete=false when any non-ENOENT read or matching decode failed.
func readNamesComplete(dir string, names []string, needle string) ([]Record, bool) {
	slices.Reverse(names)
	probe := []byte(needle)
	settled := settledScan(dir, needle)
	defer settled.Done()
	var failed atomic.Bool
	got, _ := parallel.Map(context.Background(), names, 8, func(_ context.Context, n string) (*Record, error) {
		if settled.Skip(n) {
			return nil, nil
		}
		b, _, rerr := readInto(filepath.Join(dir, n), nil)
		if rerr != nil {
			if !errors.Is(rerr, fs.ErrNotExist) && !errors.Is(rerr, errNotRegular) {
				failed.Store(true)
			}
			return nil, nil
		}
		if !bytes.Contains(b, probe) {
			settled.Note(n)
			return nil, nil
		}
		r, derr := decodeRecord(b)
		if derr != nil {
			if oldAt(dir, n) {
				settled.Note(n)
				return nil, nil
			}
			failed.Store(true)
			return nil, nil
		}
		return &r, nil
	})
	out := make([]Record, 0, len(got))
	for _, r := range got {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, !failed.Load()
}

// oldAt reports whether dir/name exists and is settled older than the racy window.
func oldAt(dir, name string) bool {
	fi, err := os.Lstat(filepath.Join(dir, name))
	return err == nil && settledOld(fi)
}

var errNotRegular = errors.New("not a regular file")

// readInto reads regular file path into buf's storage (grown as needed); returns the bytes and the buffer to reuse.
func readInto(path string, buf []byte) ([]byte, []byte, error) {
	// O_NONBLOCK: opening a FIFO with no writer returns at once instead of hanging the reader
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, buf, err
	}
	defer f.Close()
	fi, serr := f.Stat()
	if serr != nil {
		return nil, buf, serr
	}
	if !fi.Mode().IsRegular() {
		return nil, buf, errNotRegular
	}
	if cap(buf) == 0 && fi.Size() > 0 && fi.Size() < 16<<20 {
		buf = make([]byte, 0, fi.Size()+1) // +1 lets the first Read hit io.EOF without regrowing
	}
	buf = buf[:0]
	for {
		if len(buf) == cap(buf) {
			buf = slices.Grow(buf, 4096)
		}
		n, err := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, buf, nil
		}
		if err != nil {
			return nil, buf, err
		}
	}
}

// ErrNoRecord means no dispatch record matches the id.
var ErrNoRecord = errors.New("0 matches")

// noMatch is the error for n prefix matches of id; zero wraps ErrNoRecord.
func noMatch(id string, names []string, n int) error {
	why := ErrNoRecord
	if n > 0 {
		why = fmt.Errorf("%d matches", n)
	}
	return fmt.Errorf("dispatch %q: %w (see claude-code agents status); nearest: %s",
		id, why, strings.Join(nearestIDs(names, id), ", "))
}

// pruneDispatches trims the oldest records past dispatchKeep, never the ids in keep nor an active record.
func pruneDispatches(dir string, keep ...string) {
	names, err := recordNames(dir)
	if err != nil || len(names) <= dispatchKeep+dispatchPruneMargin { // best-effort: a failed listing skips this prune
		return
	}
	excess := len(names) - dispatchKeep
	for _, name := range names {
		if excess <= 0 {
			return
		}
		if slices.Contains(keep, strings.TrimSuffix(name, ".json")) || activeRecord(filepath.Join(dir, name)) {
			continue
		}
		if !removeRecord(dir, name) {
			continue
		}
		excess--
	}
}

// removeRecord deletes one dispatch record and its files under its lock; false means it was held or revived.
func removeRecord(dir, name string) bool {
	removed := false
	// best-effort: a lock that cannot be opened skips this record, as a held one does
	ran, _ := paths.TryFileLock(filepath.Join(dir, name+".lock"), 0, func() error {
		if activeRecord(filepath.Join(dir, name)) { // a claim or update may land between the caller's check and the lock
			return nil
		}
		removeRecordFiles(dir, name)
		removed = true
		return nil
	})
	return ran && removed
}

// removeRecordFiles deletes the record's files; its .lock goes last, while the caller still holds it.
func removeRecordFiles(dir, name string) {
	id := strings.TrimSuffix(name, ".json")
	_ = os.Remove(filepath.Join(dir, name))
	withActiveLock(dir, func() error {
		_ = os.Remove(filepath.Join(activeDir(dir), name))
		return nil
	})
	_ = os.Remove(filepath.Join(dir, id+".log"))
	_ = os.Remove(filepath.Join(dir, id+paths.DispatchEventsSuffix))
	_ = os.Remove(AgyLogPath(id))
	_ = os.Remove(proxy.RanIdentityPath(id))
	_ = os.Remove(filepath.Join(dir, id+wire.LiveSockSuffix))
	if marker := WatchMarker("resumed", id); marker != "" {
		_ = os.Remove(marker) // without the record's cleared claim, a rollback's leftover marker would revive the adoption
	}
	_ = os.Remove(filepath.Join(dir, name+".lock"))
}

// RecordLive reports whether rec's job is still running, reloading its record so a resumed PID counts.
func RecordLive(rec Record) bool {
	if r, err := LoadRecord(rec.ID); err == nil { // a pruned record falls back to the one given
		rec = r
	}
	if rec.PID <= 0 || !proc.Alive(rec.PID) {
		return false
	}
	got, err := proc.StartTime(rec.PID)
	return rec.PIDStart == "" || err != nil || got == rec.PIDStart // another start time is a reused pid
}

// jobLive is RecordLive, except a pid-less record counts as live for its first minute.
func jobLive(r Record) bool {
	if r.PID <= 0 {
		return r.Alive()
	}
	return RecordLive(r)
}
