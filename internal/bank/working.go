package bank

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// ErrEmptySessionID is returned when Remember is called without an explicit session ID.
var ErrEmptySessionID = errors.New("bank: working memory requires a non-empty session_id")

// Compile-time contract verification for WorkingMemory.
var _ memo.SessionForker = (*WorkingMemory)(nil)

// WorkingMemory wraps an optional read-only persistent memo.Store with session-scoped working memory.
// Forked child sessions read ancestor entries plus their own writes and commit cleanly on pass.
type WorkingMemory struct {
	mu          sync.RWMutex
	base        memo.Store
	sessionDir  string
	sessions    map[string][]memo.Entry
	parents     map[string]string
	loaded      map[string]bool
	loadLocks   map[string]*sync.Mutex
	lastUsed    map[string]time.Time
	maxSessions int
	seq         uint64
}

// NewWorkingMemory constructs a memo.SessionForker over an optional read-only base store.
func NewWorkingMemory(base memo.Store, sessionDir string) *WorkingMemory {
	return &WorkingMemory{
		base:       base,
		sessionDir: strings.TrimSpace(sessionDir),
		sessions:   make(map[string][]memo.Entry),
		parents:    make(map[string]string),
		loaded:     make(map[string]bool),
		loadLocks:  make(map[string]*sync.Mutex),
		lastUsed:   make(map[string]time.Time),
	}
}

// SetMaxSessions caps the number of in-memory root sessions retained (<= 0 disables eviction).
func (w *WorkingMemory) SetMaxSessions(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.maxSessions = n
	w.evictLocked("")
}

// Remember records a working-memory entry for sessionID, optionally appending to disk when sessionDir is configured.
func (w *WorkingMemory) Remember(_ context.Context, sessionID string, entry memo.Entry) error {
	sid, ok := normalizeSessionID(sessionID)
	if !ok {
		return ErrEmptySessionID
	}
	now := time.Now().UTC()
	w.mu.Lock()
	w.seq++
	entry = prepareSessionEntry(sid, entry, w.seq, now)
	file := w.sessionFile(sid)
	w.mu.Unlock()
	if file != "" {
		if err := statefile.AppendJSONL(file, entry, 0o600); err != nil {
			return err
		}
	}
	w.mu.Lock()
	w.sessions[sid] = append(w.sessions[sid], entry)
	w.lastUsed[sid] = now
	w.evictLocked(sid)
	w.mu.Unlock()
	return nil
}

func prepareSessionEntry(sid string, entry memo.Entry, seq uint64, now time.Time) memo.Entry {
	if entry.ID == "" {
		entry.ID = memo.EntryID(fmt.Sprintf("%s-%d", sid, seq))
	}
	if entry.DocID == "" {
		entry.DocID = memo.DocID("session:" + sid)
	}
	if entry.Path == "" {
		entry.Path = "session/" + sid
	}
	if entry.Kind == "" {
		entry.Kind = memo.EntryNote
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now
	return entry
}

// ForkSession creates a copy-on-write child session overlay reading parentID plus its own writes.
func (w *WorkingMemory) ForkSession(parentID, childID string) error {
	parent, okP := normalizeSessionID(parentID)
	child, okC := normalizeSessionID(childID)
	if !okP || !okC {
		return ErrEmptySessionID
	}
	if parent == child {
		return fmt.Errorf("bank: cannot fork session %q onto itself", child)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for cur := parent; cur != ""; cur = w.parents[cur] {
		if cur == child {
			return fmt.Errorf("bank: session fork cycle %q -> %q", parent, child)
		}
	}
	w.parents[child] = parent
	return nil
}

// CommitSession merges entries recorded in childID into parentID in one batch and clears childID.
func (w *WorkingMemory) CommitSession(ctx context.Context, childID, parentID string) error {
	child, okC := normalizeSessionID(childID)
	parent, okP := normalizeSessionID(parentID)
	if !okC || !okP {
		return ErrEmptySessionID
	}
	entries, err := w.loadOwnSession(child)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return w.ClearSession(ctx, child)
	}
	now := time.Now().UTC()
	w.mu.Lock()
	baseSeq := w.seq
	w.seq += uint64(len(entries))
	parentFile := w.sessionFile(parent)
	w.mu.Unlock()
	prepared := make([]memo.Entry, len(entries))
	for i, entry := range entries {
		prepared[i] = prepareSessionEntry(parent, entry, baseSeq+uint64(i+1), now)
	}
	if parentFile != "" {
		if err := statefile.AppendJSONLBatch(parentFile, prepared, 0o600); err != nil {
			return err
		}
	}
	w.mu.Lock()
	w.sessions[parent] = append(w.sessions[parent], prepared...)
	w.lastUsed[parent] = now
	w.evictLocked(parent)
	w.mu.Unlock()
	return w.ClearSession(ctx, child)
}

// ClearSession removes all working-memory entries for sessionID from memory and disk (if persisted).
func (w *WorkingMemory) ClearSession(_ context.Context, sessionID string) error {
	sid, ok := normalizeSessionID(sessionID)
	if !ok {
		return nil
	}
	w.mu.Lock()
	delete(w.sessions, sid)
	delete(w.parents, sid)
	delete(w.loaded, sid)
	delete(w.loadLocks, sid)
	delete(w.lastUsed, sid)
	file := w.sessionFile(sid)
	w.mu.Unlock()
	if file != "" {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("bank: clear session %q: %w", sid, err)
		}
	}
	return nil
}

// evictLocked drops the oldest inactive root sessions from memory when maxSessions is exceeded.
func (w *WorkingMemory) evictLocked(keep string) {
	if w.maxSessions <= 0 || len(w.sessions) <= w.maxSessions {
		return
	}
	isParent := make(map[string]bool, len(w.parents))
	for _, p := range w.parents {
		isParent[p] = true
	}
	for len(w.sessions) > w.maxSessions {
		victim := ""
		var oldest time.Time
		for sid := range w.sessions {
			if sid == keep || w.parents[sid] != "" || isParent[sid] {
				continue
			}
			ts := w.lastUsed[sid]
			if victim == "" || ts.Before(oldest) || (ts.Equal(oldest) && sid < victim) {
				victim, oldest = sid, ts
			}
		}
		if victim == "" {
			return
		}
		delete(w.sessions, victim)
		delete(w.loaded, victim)
		delete(w.loadLocks, victim)
		delete(w.lastUsed, victim)
	}
}

// NotesFor delegates code-node note lookup to the underlying persistent store, if present.
func (w *WorkingMemory) NotesFor(ctx context.Context, nodes []graph.NodeID) ([]memo.IndexRow, error) {
	if w == nil || w.base == nil {
		return nil, nil
	}
	return w.base.NotesFor(ctx, nodes)
}

// CheckStale delegates read-only staleness checks to the underlying persistent store, if present.
func (w *WorkingMemory) CheckStale(ctx context.Context, resolver graph.Resolver, root string) ([]memo.StaleLink, error) {
	if w == nil || w.base == nil {
		return nil, nil
	}
	return w.base.CheckStale(ctx, resolver, root)
}

// Recall blends persistent bank hits with session-scoped (and ancestor) working entries under Weights.Session.
func (w *WorkingMemory) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	res := memo.RecallResult{Request: req}
	var merged []memo.RecallHit
	if w.base != nil {
		baseReq := req
		baseReq.MaxBytes, baseReq.MaxTokens = 0, 0
		if baseReq.Limit > 0 && req.SessionID != "" {
			baseReq.Limit *= 2
		}
		baseRes, err := w.base.Recall(ctx, baseReq)
		if err != nil {
			return res, err
		}
		res.Notes = append(res.Notes, baseRes.Notes...)
		merged = append(merged, baseRes.Hits...)
	}
	if sid, ok := normalizeSessionID(req.SessionID); ok && req.Weights.Effective().Session > 0 {
		entries, err := w.loadSessionChain(sid)
		if err != nil {
			return res, err
		}
		merged = append(merged, rankSessionEntries(entries, req)...)
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].Score > merged[j].Score })
	res.Hits = merged
	applyRecallBudget(&res, req)
	return res, nil
}

func (w *WorkingMemory) loadSessionChain(sid string) ([]memo.Entry, error) {
	w.mu.RLock()
	var chain []string
	seen := map[string]bool{}
	for cur := sid; cur != "" && !seen[cur]; cur = w.parents[cur] {
		seen[cur] = true
		chain = append(chain, cur)
	}
	w.mu.RUnlock()
	// Append oldest ancestor first so child entries appear newest and take precedence.
	var combined []memo.Entry
	seenID := map[memo.EntryID]bool{}
	for i := len(chain) - 1; i >= 0; i-- {
		part, err := w.loadOwnSession(chain[i])
		if err != nil {
			return nil, err
		}
		for _, e := range part {
			if e.ID != "" && seenID[e.ID] {
				continue
			}
			seenID[e.ID] = true
			combined = append(combined, e)
		}
	}
	return combined, nil
}

func (w *WorkingMemory) loadOwnSession(sid string) ([]memo.Entry, error) {
	w.mu.RLock()
	alreadyLoaded := w.loaded[sid]
	entries := append([]memo.Entry(nil), w.sessions[sid]...)
	file := w.sessionFile(sid)
	w.mu.RUnlock()
	if alreadyLoaded || file == "" {
		return entries, nil
	}
	lock := w.sessionLoadLock(sid)
	lock.Lock()
	defer lock.Unlock()
	w.mu.RLock()
	if w.loaded[sid] {
		entries = append([]memo.Entry(nil), w.sessions[sid]...)
		w.mu.RUnlock()
		return entries, nil
	}
	w.mu.RUnlock()
	var disk []memo.Entry
	err := statefile.ScanJSONL(file, func(e memo.Entry) error {
		disk = append(disk, e)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.loaded[sid] {
		w.loaded[sid] = true
		if len(disk) > 0 {
			w.sessions[sid] = dedupeSessionEntries(disk, w.sessions[sid])
		}
		w.lastUsed[sid] = time.Now().UTC()
		w.evictLocked(sid)
	}
	return append([]memo.Entry(nil), w.sessions[sid]...), nil
}

func dedupeSessionEntries(disk, mem []memo.Entry) []memo.Entry {
	out := make([]memo.Entry, 0, len(disk)+len(mem))
	seen := make(map[memo.EntryID]bool, len(disk))
	for _, e := range disk {
		if e.ID != "" {
			seen[e.ID] = true
		}
		out = append(out, e)
	}
	for _, e := range mem {
		if e.ID != "" && seen[e.ID] {
			continue
		}
		out = append(out, e)
	}
	return out
}

func (w *WorkingMemory) sessionLoadLock(sid string) *sync.Mutex {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.loadLocks[sid]
	if m == nil {
		m = &sync.Mutex{}
		w.loadLocks[sid] = m
	}
	return m
}

func (w *WorkingMemory) sessionFile(sid string) string {
	if w.sessionDir == "" {
		return ""
	}
	return filepath.Join(w.sessionDir, sid+".jsonl")
}

func normalizeSessionID(id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String(), true
}

func rankSessionEntries(entries []memo.Entry, req memo.RecallRequest) []memo.RecallHit {
	if len(entries) == 0 {
		return nil
	}
	terms := queryTerms(req)
	weights := req.Weights.Effective()
	type scored struct {
		entry memo.Entry
		match int
		order int
	}
	var matched []scored
	for i := len(entries) - 1; i >= 0; i-- {
		m := scoreSessionEntry(entries[i], terms, req.ActivePaths)
		if len(terms) == 0 || m > 0 {
			matched = append(matched, scored{entry: entries[i], match: m, order: len(entries) - i})
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].match != matched[j].match {
			return matched[i].match > matched[j].match
		}
		return matched[i].order < matched[j].order
	})
	hits := make([]memo.RecallHit, 0, len(matched))
	for i, s := range matched {
		score := weights.Session / (rrfK + float64(i+1))
		if s.match > 0 {
			score += weights.Lex / (rrfK + float64(i+1))
		}
		name := s.entry.Title
		if name == "" {
			name = string(s.entry.ID)
		}
		hits = append(hits, memo.RecallHit{
			DocID:        s.entry.DocID,
			Path:         s.entry.Path,
			Name:         name,
			Snippet:      strings.TrimSpace(s.entry.Body),
			Score:        score,
			SessionScore: score,
		})
	}
	return hits
}

func scoreSessionEntry(e memo.Entry, terms []string, activePaths []string) int {
	score := 0
	if len(terms) > 0 {
		bag := make(map[string]bool)
		text := e.Title + " " + e.Body + " " + strings.Join(e.Tags, " ")
		for _, tok := range textx.Tokenize(text) {
			bag[tok] = true
		}
		for _, t := range terms {
			if bag[t] {
				score++
			}
		}
	}
	for _, p := range activePaths {
		if p != "" && (strings.Contains(e.Path, p) || strings.Contains(e.Body, p)) {
			score += 2
		}
	}
	return score
}
