package ctxstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	deltaPageCap      = 128
	deltaPageMaxBytes = 16 << 10
)

// applyDelta marks hits unchanged since the previous identical search and stores this page only when it differs.
func (s *Store) applyDelta(
	ctx context.Context, tx *sql.Tx, req memo.CtxSearchRequest, sid, wt string, page []scoredChunk, hits []memo.CtxHit,
) error {
	req.SessionID, req.Worktree, req.Agent = sid, wt, cmp.Or(req.Agent, "harness")
	query, err := json.Marshal(req)
	if err != nil {
		return err
	}
	key := fsx.SHA256Bytes(append([]byte("delta-v1:"), query...))
	refs := make([]string, len(hits))
	for i, hit := range hits {
		data, err := json.Marshal([]any{page[i].worktree, page[i].body, hit.Path, hit.Ord,
			hit.StartLine, hit.EndLine, hit.Context, hit.Title, hit.Snippet})
		if err != nil {
			return err
		}
		refs[i] = fsx.SHA256Bytes(data)
	}
	body, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	if len(body)+len(sid)+len(wt)+len(req.Agent)+len(key) > deltaPageMaxBytes {
		return nil
	}
	var old string
	err = tx.QueryRowContext(ctx, `SELECT body FROM delta_pages WHERE key = ?`, key).Scan(&old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var previous []string
	if err == nil && json.Unmarshal([]byte(old), &previous) != nil {
		previous = nil
	}
	if old != string(body) {
		if err := replaceDeltaPage(ctx, tx, req, key, string(body)); err != nil {
			return err
		}
	}
	for i, ref := range refs {
		note := "[unchanged " + ref[:16] + "; delta=false for text]"
		if slices.Contains(previous, ref) && len(note) < len(hits[i].Snippet) {
			hits[i].Snippet = note
		}
	}
	return nil
}

func replaceDeltaPage(ctx context.Context, tx *sql.Tx, req memo.CtxSearchRequest, key, body string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM delta_pages WHERE key = ?`, key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO delta_pages (session_id, worktree, agent, key, body, created_ts)
		VALUES (?, ?, ?, ?, ?, ?)`, req.SessionID, req.Worktree, req.Agent, key, body, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM delta_pages WHERE seq <=
		(SELECT seq FROM delta_pages ORDER BY seq DESC LIMIT 1 OFFSET ?)`, deltaPageCap)
	return err
}

func purgeDeltaPages(ctx context.Context, tx *sql.Tx, scope memo.CtxScope, sid, wt string) error {
	where, args := "", []any{}
	switch scope {
	case memo.CtxScopeSession:
		where, args = " WHERE session_id = ?", []any{sid}
	case memo.CtxScopeWorktree:
		where, args = " WHERE worktree = ?", []any{wt}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM delta_pages`+where, args...)
	return err
}
