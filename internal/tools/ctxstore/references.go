package ctxstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// IndexReference stores immutable scrubbed output under a content address scoped to its session, worktree and label.
func (s *Store) IndexReference(ctx context.Context, req memo.CtxIndexRequest) (memo.CtxIndexResult, error) {
	if s.readOnly {
		return memo.CtxIndexResult{}, fmt.Errorf("ctxstore: database is read-only")
	}
	if !isOutputPath(req.Path) {
		return memo.CtxIndexResult{}, fmt.Errorf("ctxstore: reference requires an exec:, batch: or spill: path")
	}
	req.Worktree = NormalizeWorktree(cmp.Or(req.Worktree, s.workdir))
	req.SessionID = cmp.Or(strings.TrimSpace(req.SessionID), FallbackSessionID(req.Worktree))
	req.Label = cmp.Or(strings.TrimSpace(req.Label), req.Path)
	req.Content = s.scrub(req.Content)
	hash := fsx.SHA256Bytes([]byte(req.Content))
	prefix, _, _ := strings.Cut(req.Path, ":")
	identity, err := json.Marshal([]string{req.Worktree, req.SessionID, req.Kind, req.Label, hash})
	if err != nil {
		return memo.CtxIndexResult{}, err
	}
	req.Path = prefix + ":" + fsx.SHA256Bytes(identity)
	var count int
	err = s.db.QueryRowContext(ctx, `UPDATE sources SET accessed_ts = ?
		WHERE worktree = ? AND path = ? AND session_id = ? AND sha256 = ? RETURNING chunk_count`,
		time.Now().UnixMilli(), req.Worktree, req.Path, req.SessionID, hash).Scan(&count)
	if err == nil {
		return memo.CtxIndexResult{Schema: memo.CtxSchema, Path: req.Path, Worktree: req.Worktree,
			Label: req.Label, BytesTotal: len(req.Content), ChunkCount: count}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return memo.CtxIndexResult{}, fmt.Errorf("ctxstore: reuse output: %w", err)
	}
	return s.Index(ctx, req)
}
