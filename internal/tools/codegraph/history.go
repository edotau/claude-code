package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// Co-change limits (section 1.1): recent non-merge commits, bulk commits skipped, pairs seen at least twice.
const (
	cochangeCommits   = 200
	cochangeMaxFiles  = 30
	cochangeMinCount  = 2
	cochangeTimeout   = 5 * time.Second
	cochangeSeparator = "===COMMIT==="
)

// syncHistory is step 7; a repository without commits or without git records an empty head and no error.
func (idx *Index) syncHistory(
	ctx context.Context, opts SyncOptions, report *SyncReport,
	checkout func() (string, bool), meta map[string]string,
) bool {
	head, dirty := checkout()
	values := map[string]string{metaHead: head, metaDirty: strconv.Itoa(boolInt(dirty))}
	stored := meta
	var err error
	if stored == nil {
		stored, err = readMeta(ctx, idx.db)
	}
	wrote := false
	if err == nil && metaDiffers(stored, values) {
		err = writeChangedMeta(ctx, idx.db, stored, values)
		wrote = err == nil
	}
	if err != nil {
		report.Notes = append(report.Notes, fmt.Sprintf("history: %v", err))
		return true
	}
	if opts.NoHistory || opts.ReadOnlySync || head == "" {
		return wrote
	}
	if stored[metaCochangeHead] == head {
		return wrote
	}
	if err := idx.rebuildCochange(ctx, head); err != nil {
		report.Notes = append(report.Notes, fmt.Sprintf("co-change skipped: %v", err))
		return wrote
	}
	return true
}

func metaDiffers(stored, values map[string]string) bool {
	for k, v := range values {
		if stored[k] != v {
			return true
		}
	}
	return false
}

// hasGitAncestor reports whether root or any parent directory contains a .git entry.
func hasGitAncestor(root string) bool {
	dir := filepath.Clean(root)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// readCheckout starts reading HEAD and the dirty state beside the sync; the returned func waits for both.
func readCheckout(ctx context.Context, root string) func() (head string, dirty bool) {
	if !hasGitAncestor(root) {
		return func() (string, bool) { return "", false }
	}
	var group sync.WaitGroup
	var head string
	var dirty bool
	group.Go(func() {
		if out, err := proc.Git(ctx, root, "rev-parse", "--verify", "HEAD"); err == nil {
			head = out
		}
	})
	group.Go(func() {
		if out, err := proc.Git(ctx, root, "--no-optional-locks", "status", "--porcelain"); err == nil {
			dirty = out != ""
		}
	})
	return func() (string, bool) {
		group.Wait()
		return head, dirty
	}
}

type filePair struct{ low, high int64 }

func (idx *Index) rebuildCochange(ctx context.Context, head string) error {
	logCtx, cancel := context.WithTimeout(ctx, cochangeTimeout)
	defer cancel()
	out, err := proc.Git(logCtx, idx.root, "log", "-M", "--no-merges", "--name-only",
		"--pretty=tformat:"+cochangeSeparator, "-n", strconv.Itoa(cochangeCommits))
	if err != nil {
		return err
	}
	ids, err := idx.fileIDs(ctx)
	if err != nil {
		return err
	}
	pairs := countPairs(out, ids)
	return sqlite.WithTx(ctx, idx.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM edges WHERE kind = 'co_change'"); err != nil {
			return err
		}
		for pair, count := range pairs {
			if count < cochangeMinCount {
				continue
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO edges(src, dst, kind, tier, count)
				VALUES(?, ?, 'co_change', 'inferred', ?)`, pair.low, pair.high, count)
			if err != nil {
				return err
			}
		}
		return writeMeta(ctx, tx, map[string]string{metaCochangeHead: head})
	})
}

func (idx *Index) fileIDs(ctx context.Context) (map[string]int64, error) {
	ids := make(map[string]int64)
	err := queryRows(ctx, idx.db, "SELECT path, id FROM nodes WHERE kind = 'file'", nil, func(rows *sql.Rows) error {
		var rel string
		var id int64
		if err := rows.Scan(&rel, &id); err != nil {
			return err
		}
		ids[rel] = id
		return nil
	})
	return ids, err
}

// countPairs counts unordered pairs of indexed files per commit, smaller row id first.
func countPairs(log string, ids map[string]int64) map[filePair]int {
	pairs := make(map[filePair]int)
	for commit := range strings.SplitSeq(log, cochangeSeparator) {
		var files []int64
		listed := 0
		for line := range strings.SplitSeq(commit, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			listed++
			if id, ok := ids[line]; ok {
				files = append(files, id)
			}
		}
		if listed > cochangeMaxFiles {
			continue
		}
		for i, a := range files {
			for _, b := range files[i+1:] {
				if a != b {
					pairs[filePair{min(a, b), max(a, b)}]++
				}
			}
		}
	}
	return pairs
}
