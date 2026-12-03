package codegraph

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	cochangeLookback = 200
	cochangeMaxFiles = 30
	cochangeMinCount = 2
	cochangeTimeout  = 5 * time.Second
)

type cochangePair struct {
	a, b string
}

// syncCochange updates co-change pair counts from recent git history whenever HEAD changes.
func (g *Graph) syncCochange(ctx context.Context) (bool, error) {
	tctx, cancel := context.WithTimeout(ctx, cochangeTimeout)
	defer cancel()
	headLines, ok, _ := proc.Git(tctx, g.root, "rev-parse", "HEAD")
	if !ok || len(headLines) == 0 {
		return false, nil
	}
	head := strings.TrimSpace(headLines[0])
	if head == "" || g.metaValue(ctx, "cochange_head") == head {
		return false, nil
	}
	lines, ok, _ := proc.Git(tctx, g.root, "log", "-n", strconv.Itoa(cochangeLookback), "--no-merges", "--pretty=format:---", "--name-only")
	if !ok {
		return false, nil
	}
	counts := tallyCochange(lines)
	if err := g.writeCochange(ctx, head, counts); err != nil {
		return false, err
	}
	return true, nil
}

func (g *Graph) metaValue(ctx context.Context, key string) string {
	var val string
	if err := g.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val); err != nil {
		return ""
	}
	return val
}

func tallyCochange(lines []string) map[cochangePair]int {
	counts := map[cochangePair]int{}
	var batch []string
	for _, raw := range lines {
		s := strings.TrimSpace(raw)
		if s == "---" {
			addCommitPairs(counts, batch)
			batch = batch[:0]
			continue
		}
		if clean := cleanCochangePath(s); clean != "" {
			batch = append(batch, clean)
		}
	}
	addCommitPairs(counts, batch)
	return counts
}

func cleanCochangePath(s string) string {
	if s == "" {
		return ""
	}
	clean := path.Clean(filepath.ToSlash(s))
	if clean == "." || skipWalkName(clean) {
		return ""
	}
	return clean
}

func addCommitPairs(counts map[cochangePair]int, batch []string) {
	if len(batch) < 2 || len(batch) > cochangeMaxFiles {
		return
	}
	unique := dedupStrings(slices.Clone(batch))
	if len(unique) < 2 || len(unique) > cochangeMaxFiles {
		return
	}
	for i := range unique {
		for j := i + 1; j < len(unique); j++ {
			counts[cochangePair{a: unique[i], b: unique[j]}]++
		}
	}
}

func (g *Graph) writeCochange(ctx context.Context, head string, counts map[cochangePair]int) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM cochange`); err != nil {
		return err
	}
	for pair, n := range counts {
		if n < cochangeMinCount {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cochange(file_a, file_b, count) VALUES(?, ?, ?)`,
			pair.a, pair.b, n); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('cochange_head', ?)`, head); err != nil {
		return err
	}
	return tx.Commit()
}
