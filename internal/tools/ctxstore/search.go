package ctxstore

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

const (
	rrfK           = 60.0
	perQueryLimit  = 30
	maxSearchLimit = 25
)

type scoredChunk struct {
	id        int64
	worktree  string
	path      string
	ord       int
	startLine int
	endLine   int
	context   string
	title     string
	body      string
	rrfScore  float64
	matches   int
}

// Index scrubs, semantically chunks, and upserts one content source into SQLite external-content FTS5.
func (s *Store) Index(ctx context.Context, req memo.CtxIndexRequest) (memo.CtxIndexResult, error) {
	if s.readOnly {
		return memo.CtxIndexResult{}, fmt.Errorf("ctxstore: database is read-only")
	}
	wt := req.Worktree
	if wt != ExternalWorktree {
		wt = NormalizeWorktree(cmp.Or(req.Worktree, s.workdir))
	}
	sid := cmp.Or(strings.TrimSpace(req.SessionID), FallbackSessionID(wt))
	targetPath := cmp.Or(strings.TrimSpace(req.Path), strings.TrimSpace(req.Label), "output")
	label := cmp.Or(strings.TrimSpace(req.Label), targetPath)
	kind := cmp.Or(strings.TrimSpace(req.Kind), "content")
	scrubbed := s.scrub(req.Content)
	chunks := ChunkContent(scrubbed, targetPath, kind)
	prep := preparedSource{
		worktree: wt, path: targetPath, label: label, kind: kind,
		content: scrubbed, sha256: fsx.SHA256Bytes([]byte(scrubbed)), mtimeNS: req.MtimeNS, chunks: chunks,
	}
	if err := s.commitPreparedSources(ctx, []preparedSource{prep}, sid, req.Agent, wt); err != nil {
		return memo.CtxIndexResult{}, err
	}
	return memo.CtxIndexResult{
		Schema: memo.CtxSchema, Path: targetPath, Worktree: wt, Label: label,
		BytesTotal: len(scrubbed), ChunkCount: len(chunks), Reindexed: true,
	}, nil
}

// Search performs optional Just-In-Time target indexing followed by Porter BM25 + Trigram Reciprocal Rank Fusion.
func (s *Store) Search(ctx context.Context, req memo.CtxSearchRequest) (memo.CtxSearchResult, error) {
	return s.search(ctx, req, false)
}

// SearchDelta replaces unchanged snippets from the previous identical session search with compact references.
func (s *Store) SearchDelta(ctx context.Context, req memo.CtxSearchRequest) (memo.CtxSearchResult, error) {
	return s.search(ctx, req, true)
}

func (s *Store) search(ctx context.Context, req memo.CtxSearchRequest, delta bool) (memo.CtxSearchResult, error) {
	wt := NormalizeWorktree(cmp.Or(req.Worktree, s.workdir))
	cfg := s.config(wt)
	sid := cmp.Or(strings.TrimSpace(req.SessionID), FallbackSessionID(wt))
	scope := req.Scope
	if !scope.IsValid() {
		scope = cfg.DefaultScope
	}
	limit := min(max(1, cmp.Or(req.Limit, 5)), maxSearchLimit)
	offset := max(0, req.Offset)
	snippetCap := cmp.Or(req.MaxSnippetBytes, cfg.MaxSnippetBytes)
	s.pruneDue(ctx, cfg)
	targets, skipped, idxFiles, idxBytes, err := s.ensureTargetsIndexed(ctx, req.Paths, wt, sid, req.Agent, req.Depth)
	if err != nil {
		return memo.CtxSearchResult{}, err
	}
	whereSQL, whereArgs := buildFilterSQL(targets, scope, sid, wt)
	var ranked []scoredChunk
	err = withReadTx(ctx, s.db, func(tx *sql.Tx) error {
		ranked, err = runFusedQueries(ctx, tx, req.Queries, whereSQL, whereArgs, req.Reverse)
		return err
	})
	if err != nil {
		return memo.CtxSearchResult{}, err
	}
	page := paginateChunks(ranked, offset, limit)
	hits := formatChunkHits(page, req.Queries, snippetCap)
	effScope := scope
	if len(targets) > 0 {
		effScope = "path"
	}
	res := memo.CtxSearchResult{
		Schema: memo.CtxSchema, Queries: req.Queries, Paths: cleanStrings(req.Paths), Scope: effScope,
		Reverse: req.Reverse, TotalMatches: len(ranked), Returned: len(hits), Offset: offset, Limit: limit,
		Hits: hits, SkippedDirs: skipped, IndexedFiles: idxFiles, IndexedBytes: idxBytes,
	}
	req.Scope, req.Limit, req.Offset, req.MaxSnippetBytes = scope, limit, offset, snippetCap
	return s.finishSearch(ctx, req, res, sid, wt, page, delta)
}

func (s *Store) finishSearch(ctx context.Context, req memo.CtxSearchRequest, res memo.CtxSearchResult,
	sid, wt string, page []scoredChunk, delta bool,
) (memo.CtxSearchResult, error) {
	if s.readOnly {
		return res, nil
	}
	rawBytes := estimateHitsBytes(res.Hits)
	useDelta := delta && (req.SessionID != "" || ResolveEnvSessionID() != "")
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		touchHitSources(ctx, tx, page)
		if useDelta {
			if err := s.applyDelta(ctx, tx, req, sid, wt, page, res.Hits); err != nil {
				return fmt.Errorf("ctxstore: delta page: %w", err)
			}
		}
		_ = s.insertEvent(ctx, tx, memo.CtxEvent{SessionID: sid, Worktree: wt, Agent: cmp.Or(req.Agent, "harness"),
			Kind: "search", Tool: "ctx_search", Path: strings.Join(res.Paths, ", "), OK: true,
			RawBytes: rawBytes, ReturnedBytes: estimateHitsBytes(res.Hits), Body: fmt.Sprintf("ctx_search: %d hits", len(res.Hits))})
		return nil
	})
	if err != nil {
		return memo.CtxSearchResult{}, err
	}
	return res, nil
}

// querier is a *sql.DB or *sql.Tx, so ranked reads share one read transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// execer is a *sql.DB or *sql.Tx, so a search's writes share one write transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// withReadTx runs fn in one deferred read transaction, so its statements take the WAL read lock once.
func withReadTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("ctxstore: begin read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

func runFusedQueries(
	ctx context.Context, db querier, queries []string, whereSQL string, whereArgs []any, reverse bool,
) ([]scoredChunk, error) {
	byID := make(map[int64]*scoredChunk, 32)
	porter := ftsQuery{"chunks_porter", "bm25(chunks_porter, 2.0, 1.0)", whereSQL, whereArgs, reverse}
	tri := ftsQuery{"chunks_tri", "bm25(chunks_tri)", whereSQL, whereArgs, reverse}
	for _, rawQ := range queries {
		q := strings.TrimSpace(rawQ)
		if q == "" {
			continue
		}
		if and, or := sanitizePorterExprs(q); and != "" {
			if err := collectRanks(ctx, db, porter, and, or, byID); err != nil {
				return nil, err
			}
		}
		if and, or := sanitizeTrigramExprs(q); and != "" {
			if err := collectRanks(ctx, db, tri, and, or, byID); err != nil {
				return nil, err
			}
		}
	}
	all := make([]scoredChunk, 0, len(byID))
	for _, item := range byID {
		all = append(all, *item)
	}
	slices.SortFunc(all, func(a, b scoredChunk) int {
		if reverse && a.ord != b.ord {
			return cmp.Compare(b.ord, a.ord)
		}
		if a.rrfScore != b.rrfScore {
			return cmp.Compare(b.rrfScore, a.rrfScore)
		}
		return cmp.Compare(a.id, b.id)
	})
	return all, nil
}

// ftsQuery is one FTS5 table's ranked select; reverse takes the latest matching chunks, not the best ranked.
type ftsQuery struct {
	table, bm25 string
	whereSQL    string
	whereArgs   []any
	reverse     bool
}

func (q ftsQuery) sql() string {
	order := q.bm25
	if q.reverse {
		order = "c.ord DESC"
	}
	return `
		SELECT c.id, s.worktree, s.path, c.ord, c.start_line, c.end_line, c.context, c.title, c.body
		FROM ` + q.table + `
		JOIN chunks_doc c ON c.id = ` + q.table + `.rowid
		JOIN sources s ON s.id = c.source_id
		WHERE ` + q.table + ` MATCH ?` + q.whereSQL + `
		ORDER BY ` + order + `
		LIMIT ?`
}

// collectRanks runs the AND expression and falls back to the OR expression when it matches nothing.
func collectRanks(
	ctx context.Context, db querier, q ftsQuery, exprAND, exprOR string, byID map[int64]*scoredChunk,
) error {
	found, err := queryRankedChunks(ctx, db, q, exprAND, byID)
	if err != nil || found > 0 || exprOR == "" || exprOR == exprAND {
		return err
	}
	_, err = queryRankedChunks(ctx, db, q, exprOR, byID)
	return err
}

func queryRankedChunks(
	ctx context.Context, db querier, q ftsQuery, matchExpr string, byID map[int64]*scoredChunk,
) (int, error) {
	args := make([]any, 0, len(q.whereArgs)+2)
	args = append(args, matchExpr)
	args = append(args, q.whereArgs...)
	args = append(args, perQueryLimit)
	rows, err := db.QueryContext(ctx, q.sql(), args...)
	if err != nil {
		return 0, fmt.Errorf("ctxstore: search %s: %w", q.table, err)
	}
	defer func() { _ = rows.Close() }()
	rankIdx := 0
	for rows.Next() {
		var item scoredChunk
		if err := rows.Scan(
			&item.id, &item.worktree, &item.path, &item.ord, &item.startLine, &item.endLine,
			&item.context, &item.title, &item.body,
		); err != nil {
			return rankIdx, fmt.Errorf("ctxstore: search %s: %w", q.table, err)
		}
		rrf := 1.0 / (rrfK + float64(rankIdx+1))
		rankIdx++
		if existing, ok := byID[item.id]; ok {
			existing.rrfScore += rrf
			existing.matches++
		} else {
			item.rrfScore = rrf
			item.matches = 1
			byID[item.id] = &item
		}
	}
	return rankIdx, rows.Err()
}

func sanitizePorterExprs(query string) (andExpr, orExpr string) {
	tokens := extractWordTokens(query, 1)
	if len(tokens) == 0 {
		return "", ""
	}
	quoted := quoteFTSTokens(tokens)
	return strings.Join(quoted, " "), strings.Join(quoted, " OR ")
}

func sanitizeTrigramExprs(query string) (andExpr, orExpr string) {
	tokens := extractTrigramTokens(query)
	if len(tokens) == 0 {
		return "", ""
	}
	quoted := quoteFTSTokens(tokens)
	return strings.Join(quoted, " "), strings.Join(quoted, " OR ")
}

func extractWordTokens(s string, minRunes int) []string {
	var out []string
	var cur strings.Builder
	runes := 0
	flush := func() {
		if runes >= minRunes {
			tok := cur.String()
			if !slices.Contains(out, tok) {
				out = append(out, tok)
			}
		}
		cur.Reset()
		runes = 0
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
			runes++
		} else {
			flush()
		}
	}
	flush()
	return out
}

func extractTrigramTokens(s string) []string {
	var out []string
	for field := range strings.FieldsSeq(s) {
		clean := strings.Trim(field, `"'()[]{}<>,;`)
		if len([]rune(clean)) >= 3 && !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	if len(out) > 0 {
		return out
	}
	return extractWordTokens(s, 3)
}

func quoteFTSTokens(tokens []string) []string {
	out := make([]string, len(tokens))
	for i, t := range tokens {
		out[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	return out
}

func buildFilterSQL(targets []resolvedTarget, scope memo.CtxScope, sessionID, normWT string) (string, []any) {
	if len(targets) > 0 {
		var branches []string
		var args []any
		for _, t := range targets {
			if t.isOutput {
				branches = append(branches, `(s.path = ?)`)
				args = append(args, t.path)
			} else if t.isDir && t.path == "" {
				branches = append(branches, `(s.worktree = ? AND s.path NOT LIKE 'http://%' AND s.path NOT LIKE 'https://%' AND s.path NOT LIKE 'exec:%' AND s.path NOT LIKE 'batch:%' AND s.path NOT LIKE 'spill:%')`)
				args = append(args, t.worktree)
			} else if t.isDir {
				branches = append(branches, `(s.worktree = ? AND substr(s.path, 1, length(?)) = ?)`)
				args = append(args, t.worktree, t.path, t.path)
			} else {
				branches = append(branches, `(s.worktree = ? AND s.path = ?)`)
				args = append(args, t.worktree, t.path)
			}
		}
		return " AND (" + strings.Join(branches, " OR ") + ")", args
	}
	switch scope {
	case memo.CtxScopeAll:
		return "", nil
	case memo.CtxScopeSession:
		if sessionID != "" {
			return " AND s.session_id = ?", []any{sessionID}
		}
	}
	if normWT != "" {
		return " AND s.worktree = ?", []any{normWT}
	}
	return "", nil
}

func paginateChunks(ranked []scoredChunk, offset, limit int) []scoredChunk {
	if offset >= len(ranked) {
		return nil
	}
	end := min(len(ranked), offset+limit)
	return ranked[offset:end]
}

func touchHitSources(ctx context.Context, tx execer, page []scoredChunk) {
	if len(page) == 0 {
		return
	}
	nowMS := time.Now().UnixMilli()
	seen := make(map[string]bool, len(page))
	for _, h := range page {
		key := h.worktree + "\x00" + h.path
		if !seen[key] {
			seen[key] = true
			_, _ = tx.ExecContext(ctx, `UPDATE sources SET accessed_ts = ? WHERE worktree = ? AND path = ?`,
				nowMS, h.worktree, h.path)
		}
	}
}

func formatChunkHits(page []scoredChunk, queries []string, snippetCap int) []memo.CtxHit {
	out := make([]memo.CtxHit, len(page))
	for i, h := range page {
		out[i] = memo.CtxHit{
			Path:      h.path,
			Ord:       h.ord,
			StartLine: max(1, h.startLine),
			EndLine:   max(1, h.endLine),
			Context:   cmp.Or(h.context, h.title, h.path),
			Title:     cmp.Or(h.title, h.path),
			RRFScore:  math.Round(h.rrfScore*100000) / 100000,
			Matches:   h.matches,
			Snippet:   GenerateSnippet(h.body, queries, h.context, h.startLine, snippetCap),
		}
	}
	return out
}

func estimateHitsBytes(hits []memo.CtxHit) int {
	n := 0
	for _, h := range hits {
		n += len(h.Path) + len(h.Context) + len(h.Snippet) + 32
	}
	return n
}

func cleanStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// RecordEvent appends one context-saving execution, batch, search, or spill record to the journal.
func (s *Store) RecordEvent(ctx context.Context, ev memo.CtxEvent) error {
	if s.readOnly {
		return nil
	}
	return s.insertEvent(ctx, s.db, ev)
}

// insertEvent writes one journal row through db, which may be the caller's open transaction.
func (s *Store) insertEvent(ctx context.Context, db execer, ev memo.CtxEvent) error {
	wt := NormalizeWorktree(cmp.Or(ev.Worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(ev.SessionID), FallbackSessionID(wt))
	now := time.Now().UTC()
	okInt := 0
	if ev.OK {
		okInt = 1
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO events (
			session_id, worktree, agent, kind, tool, key, path, ok, exit_code, raw_bytes, returned_bytes, body, created_ts, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, sid, wt, cmp.Or(ev.Agent, "harness"), cmp.Or(ev.Kind, "tool"), ev.Tool, ev.Key, ev.Path,
		okInt, ev.ExitCode, ev.RawBytes, ev.ReturnedBytes, s.scrub(ev.Body), now.UnixMilli(), now.Format(time.RFC3339))
	return err
}

// Stats computes byte and token savings for a session ("all" aggregates across the whole database).
func (s *Store) Stats(ctx context.Context, sessionID, worktree string) (memo.CtxStats, error) {
	wt := NormalizeWorktree(cmp.Or(worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(sessionID), FallbackSessionID(wt))
	cfg := s.config(wt)
	st := memo.CtxStats{
		Schema: memo.CtxSchema, SessionID: sid, DBSizeBytes: s.dbSizeBytes(),
		MaxPreviewBytes: cfg.MaxPreviewBytes, MaxAutoIndexBytes: cfg.MaxAutoIndexBytes, MaxScanBytes: cfg.MaxScanBytes,
	}
	evWhere, srcWhere := ` WHERE session_id = ?`, ` WHERE session_id = ?`
	var args []any
	if sid == "all" || sid == "lifetime" {
		evWhere, srcWhere = "", ""
	} else {
		args = []any{sid}
	}
	_ = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(MAX(raw_bytes, returned_bytes)), 0),
		       COALESCE(SUM(returned_bytes), 0),
		       COALESCE(SUM(MAX(0, raw_bytes - returned_bytes)), 0)
		FROM events`+evWhere, args...,
	).Scan(&st.Calls, &st.TotalRawBytes, &st.TotalReturnedBytes, &st.KeptOutBytes)
	_ = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(chunk_count), 0)
		FROM sources`+srcWhere, args...,
	).Scan(&st.SourcesCount, &st.ChunksCount)
	if st.TotalRawBytes > 0 {
		st.SavingsPercent = math.Round((float64(st.KeptOutBytes)/float64(st.TotalRawBytes))*1000) / 10
	}
	st.TokensKeptOut = (st.KeptOutBytes + 2) / 4
	return st, nil
}

// Resume returns recent indexed sources and event pointers for a session, or one event when seq > 0.
func (s *Store) Resume(ctx context.Context, sessionID, worktree string, seq int64, limit int) (memo.CtxResume, error) {
	wt := NormalizeWorktree(cmp.Or(worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(sessionID), FallbackSessionID(wt))
	if seq > 0 {
		ev, err := s.eventBySeq(ctx, seq)
		if err != nil {
			return memo.CtxResume{}, err
		}
		return memo.CtxResume{Schema: memo.CtxSchema, SessionID: sid, Event: &ev}, nil
	}
	if limit <= 0 {
		limit = 5
	}
	st, _ := s.Stats(ctx, sid, wt)
	srcs, _ := s.recentSources(ctx, sid, limit)
	evs, _ := s.recentEvents(ctx, sid, limit)
	return memo.CtxResume{
		Schema: memo.CtxSchema, SessionID: sid, Stats: st, RecentSources: srcs, RecentEvents: evs,
	}, nil
}

func (s *Store) eventBySeq(ctx context.Context, seq int64) (memo.CtxEvent, error) {
	var ev memo.CtxEvent
	var okInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT seq, session_id, worktree, agent, kind, tool, key, path, ok, exit_code, raw_bytes, returned_bytes, body, created_at
		FROM events WHERE seq = ?`, seq,
	).Scan(&ev.Seq, &ev.SessionID, &ev.Worktree, &ev.Agent, &ev.Kind, &ev.Tool, &ev.Key, &ev.Path,
		&okInt, &ev.ExitCode, &ev.RawBytes, &ev.ReturnedBytes, &ev.Body, &ev.CreatedAt)
	if err != nil {
		return ev, fmt.Errorf("ctxstore: event #%d not found", seq)
	}
	ev.OK = okInt != 0
	return ev, nil
}

func (s *Store) recentSources(ctx context.Context, sid string, limit int) ([]memo.CtxSource, error) {
	q := `SELECT path, worktree, session_id, agent, kind, label, bytes_total, chunk_count, created_at FROM sources`
	var args []any
	if sid != "all" && sid != "lifetime" {
		q += ` WHERE session_id = ?`
		args = append(args, sid)
	}
	q += ` ORDER BY created_ts DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []memo.CtxSource
	for rows.Next() {
		var src memo.CtxSource
		if err := rows.Scan(&src.Path, &src.Worktree, &src.SessionID, &src.Agent, &src.Kind, &src.Label, &src.BytesTotal, &src.ChunkCount, &src.CreatedAt); err == nil {
			out = append(out, src)
		}
	}
	return out, rows.Err()
}

func (s *Store) recentEvents(ctx context.Context, sid string, limit int) ([]memo.CtxEvent, error) {
	q := `SELECT seq, session_id, worktree, agent, kind, tool, key, path, ok, exit_code, raw_bytes, returned_bytes, created_at FROM events`
	var args []any
	if sid != "all" && sid != "lifetime" {
		q += ` WHERE session_id = ?`
		args = append(args, sid)
	}
	q += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []memo.CtxEvent
	for rows.Next() {
		var ev memo.CtxEvent
		var okInt int
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.Worktree, &ev.Agent, &ev.Kind, &ev.Tool, &ev.Key, &ev.Path, &okInt, &ev.ExitCode, &ev.RawBytes, &ev.ReturnedBytes, &ev.CreatedAt); err == nil {
			ev.OK = okInt != 0
			out = append(out, ev)
		}
	}
	return out, rows.Err()
}

// Purge deletes indexed sources, FTS5 entries, and journal events for the requested scope.
func (s *Store) Purge(ctx context.Context, scope memo.CtxScope, sessionID, worktree string) (memo.CtxPurgeResult, error) {
	if s.readOnly {
		return memo.CtxPurgeResult{}, fmt.Errorf("ctxstore: database is read-only")
	}
	eff := scope.Effective()
	wt := NormalizeWorktree(cmp.Or(worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(sessionID), FallbackSessionID(wt))
	out := memo.CtxPurgeResult{Schema: memo.CtxSchema, OK: true, Scope: eff, SessionID: sid, Worktree: wt}
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		out.SourcesRemoved, out.EventsRemoved, err = purgeTx(ctx, tx, eff, sid, wt)
		return err
	})
	return out, err
}

func purgeTx(ctx context.Context, tx *sql.Tx, scope memo.CtxScope, sid, wt string) (srcs, evs int64, err error) {
	if err := purgeDeltaPages(ctx, tx, scope, sid, wt); err != nil {
		return 0, 0, err
	}
	switch scope {
	case memo.CtxScopeAll:
		if _, err = tx.ExecContext(ctx, `DELETE FROM chunks_doc`); err != nil {
			return 0, 0, err
		}
		resS, err := tx.ExecContext(ctx, `DELETE FROM sources`)
		if err != nil {
			return 0, 0, err
		}
		resE, err := tx.ExecContext(ctx, `DELETE FROM events`)
		if err != nil {
			return 0, 0, err
		}
		srcs, _ = resS.RowsAffected()
		evs, _ = resE.RowsAffected()
		return srcs, evs, nil
	case memo.CtxScopeWorktree:
		return deleteScopedRows(ctx, tx, `worktree = ?`, wt)
	default:
		return deleteScopedRows(ctx, tx, `session_id = ?`, sid)
	}
}

func deleteScopedRows(ctx context.Context, tx *sql.Tx, where string, arg any) (srcs, evs int64, err error) {
	if _, err = tx.ExecContext(ctx, `DELETE FROM chunks_doc WHERE source_id IN (SELECT id FROM sources WHERE `+where+`)`, arg); err != nil {
		return 0, 0, err
	}
	resS, err := tx.ExecContext(ctx, `DELETE FROM sources WHERE `+where, arg)
	if err != nil {
		return 0, 0, err
	}
	resE, err := tx.ExecContext(ctx, `DELETE FROM events WHERE `+where, arg)
	if err != nil {
		return 0, 0, err
	}
	srcs, _ = resS.RowsAffected()
	evs, _ = resE.RowsAffected()
	return srcs, evs, nil
}
