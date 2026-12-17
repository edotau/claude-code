package ctxstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

func (s *Store) removeMissingFiles(ctx context.Context, worktree, path string) error {
	if s.readOnly {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM sources WHERE worktree = ? AND kind = 'file'`, worktree)
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			_ = rows.Close()
			return err
		}
		if !sourceInTarget(candidate, path) {
			continue
		}
		abs := candidate
		if worktree != ExternalWorktree {
			abs = filepath.Join(worktree, filepath.FromSlash(candidate))
		}
		if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, candidate)
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil || len(missing) == 0 {
		return err
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, path := range missing {
			if err := deleteSourcesWhere(ctx, tx, `worktree = ? AND path = ? AND kind = 'file'`, worktree, path); err != nil {
				return err
			}
		}
		return nil
	})
}

func sourceInTarget(candidate, target string) bool {
	if target == "/" {
		return true
	}
	return candidate == target || (strings.HasSuffix(target, "/") && strings.HasPrefix(candidate, target))
}

func (s *Store) deleteFileSource(ctx context.Context, worktree, path string) error {
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		return deleteSourcesWhere(ctx, tx, `worktree = ? AND path = ? AND kind = 'file'`, worktree, path)
	})
}
