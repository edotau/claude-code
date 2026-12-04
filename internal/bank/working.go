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

// WorkingMemory wraps an optional read-only persistent memo.Store with session-scoped working memory.
// When sessionDir is empty entries stay purely in memory; otherwise entries append to <sessionDir>/<id>.jsonl.
type WorkingMemory struct {
	mu         sync.RWMutex
	base       memo.Store
	sessionDir string
	sessions   map[string][]memo.Entry
	loaded     map[string]bool
	seq        uint64
}

// NewWorkingMemory constructs a memo.WorkingStore over an optional read-only base store.
func NewWorkingMemory(base memo.Store, sessionDir string) *WorkingMemory {
	return &WorkingMemory{
		base:       base,
		sessionDir: strings.TrimSpace(sessionDir),
		sessions:   make(map[string][]memo.Entry),
		loaded:     make(map[string]bool),
	}
}

// Remember records a working-memory entry for sessionID, optionally appending to disk when sessionDir is configured.
func (w *WorkingMemory) Remember(_ context.Context, sessionID string, entry memo.Entry) error {
	sid := normalizeSessionID(sessionID)
	now := time.Now().UTC()
	w.mu.Lock()
	w.seq++
	if entry.ID == "" {
		entry.ID = memo.EntryID(fmt.Sprintf("%s-%d", sid, w.seq))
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
	w.sessions[sid] = append(w.sessions[sid], entry)
	file := w.sessionFile(sid)
	w.mu.Unlock()
	if file != "" {
		return statefile.AppendJSONL(file, entry, 0o600)
	}
	return nil
}

// ClearSession removes all working-memory entries for sessionID from memory and disk (if persisted).
func (w *WorkingMemory) ClearSession(_ context.Context, sessionID string) error {
	sid := normalizeSessionID(sessionID)
	w.mu.Lock()
	delete(w.sessions, sid)
	delete(w.loaded, sid)
	file := w.sessionFile(sid)
	w.mu.Unlock()
	if file != "" {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("bank: clear session %q: %w", sid, err)
		}
	}
	return nil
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

// Recall blends persistent bank hits with session-scoped working entries under req.Weights.Effective().Session.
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
	if req.SessionID != "" {
		entries, err := w.loadSession(req.SessionID)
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

func (w *WorkingMemory) loadSession(sessionID string) ([]memo.Entry, error) {
	sid := normalizeSessionID(sessionID)
	w.mu.RLock()
	entries := append([]memo.Entry(nil), w.sessions[sid]...)
	alreadyLoaded := w.loaded[sid]
	file := w.sessionFile(sid)
	w.mu.RUnlock()
	if alreadyLoaded || file == "" {
		return entries, nil
	}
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
			w.sessions[sid] = append(disk, w.sessions[sid]...)
		}
	}
	return append([]memo.Entry(nil), w.sessions[sid]...), nil
}

func (w *WorkingMemory) sessionFile(sid string) string {
	if w.sessionDir == "" {
		return ""
	}
	return filepath.Join(w.sessionDir, sid+".jsonl")
}

func normalizeSessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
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
