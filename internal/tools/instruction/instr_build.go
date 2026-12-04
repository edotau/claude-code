package instruction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

type fileStamp struct {
	size  int64
	mtime int64
}

// One transaction keeps fingerprints, section rows and FTS postings on the same corpus generation.
func (idx *Index) Build(ctx context.Context) (BuildStats, error) {
	start := time.Now()
	var stats BuildStats
	err := sqlite.WithTx(ctx, idx.db, func(tx *sql.Tx) error {
		files, err := discover(idx.root)
		if err != nil {
			return err
		}
		have, err := storedFiles(ctx, tx)
		if err != nil {
			return err
		}
		stats.Files = len(files)
		for source, stamp := range files {
			old, exists := have[source]
			delete(have, source)
			if exists && old == stamp {
				stats.Unchanged++
				continue
			}
			if err := idx.replaceFile(ctx, tx, source, stamp); err != nil {
				return fmt.Errorf("instruction: %s: %w", source, err)
			}
			stats.Read++
		}
		for source := range have {
			if _, err := tx.ExecContext(ctx, `DELETE FROM instruction_files WHERE source=?`, source); err != nil {
				return err
			}
			stats.Removed++
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM instruction_sections`).Scan(&stats.Sections)
	})
	stats.Elapsed = time.Since(start)
	return stats, err
}

func discover(root string) (map[string]fileStamp, error) {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return nil, fmt.Errorf("instruction root %s: %w", root, err)
	}
	candidates := []string{"CLAUDE.md"}
	for _, dir := range []string{"rules", "skills"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if dir == "skills" && (e.IsDir() || e.Type()&os.ModeSymlink != 0) {
				candidates = append(candidates, dir+"/"+e.Name()+"/SKILL.md")
			}
			if dir == "rules" && !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				candidates = append(candidates, dir+"/"+e.Name())
			}
		}
	}
	return statCandidates(root, candidates)
}

func statCandidates(root string, candidates []string) (map[string]fileStamp, error) {
	files := make(map[string]fileStamp, len(candidates))
	for _, source := range candidates {
		info, err := os.Stat(filepath.Join(root, source))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("instruction: %s is not a regular file", source)
		}
		files[source] = fileStamp{size: info.Size(), mtime: info.ModTime().UnixNano()}
	}
	return files, nil
}

func storedFiles(ctx context.Context, tx *sql.Tx) (files map[string]fileStamp, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT source, size, mtime FROM instruction_files`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	files = map[string]fileStamp{}
	for rows.Next() {
		var source string
		var stamp fileStamp
		if err := rows.Scan(&source, &stamp.size, &stamp.mtime); err != nil {
			return nil, err
		}
		files[source] = stamp
	}
	return files, rows.Err()
}

func (idx *Index) replaceFile(ctx context.Context, tx *sql.Tx, source string, stamp fileStamp) error {
	filename := filepath.Join(idx.root, source)
	raw, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	info, err := os.Stat(filename)
	if err != nil {
		return err
	}
	if stamp.size != int64(len(raw)) || stamp.mtime != info.ModTime().UnixNano() || stamp.size != info.Size() {
		return fmt.Errorf("source changed while indexing; retry Build")
	}
	sections, err := parseSections(source, string(raw))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM instruction_files WHERE source=?`, source); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO instruction_files VALUES(?,?,?)`, source, stamp.size, stamp.mtime); err != nil {
		return err
	}
	for _, section := range sections {
		if err := insertSection(ctx, tx, section); err != nil {
			return err
		}
	}
	return nil
}

func insertSection(ctx context.Context, tx *sql.Tx, s Section) error {
	paths, err := json.Marshal(s.Paths)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO instruction_sections(id,source,heading,title,body,paths,scope)
		VALUES(?,?,?,?,?,?,?)`, s.ID, s.Source, s.Heading, s.Title, s.Body, string(paths), s.Scope)
	return err
}
