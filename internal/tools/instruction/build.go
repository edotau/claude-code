package instruction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
		files, err := discover(idx.root, idx.manifest.Sources)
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

// An index without a manifest keeps the three trees the harness has always indexed.
var defaultSources = []SourceSpec{{Glob: "CLAUDE.md"}, {Glob: "rules/*.md"}, {Glob: "skills/*/SKILL.md"}}

func discover(root string, sources []SourceSpec) (map[string]fileStamp, error) {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return nil, fmt.Errorf("instruction root %s: %w", root, err)
	}
	if len(sources) == 0 {
		sources = defaultSources
	}
	var candidates []string
	for _, spec := range sources {
		matches, err := expandGlob(root, spec.Glob)
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			if !anyGlob(spec.Exclude, m) {
				candidates = append(candidates, m)
			}
		}
	}
	return statCandidates(root, candidates)
}

// Only a glob with a doublestar needs a walk; DirFS stat follows a symlinked skill directory as the old listing did.
func expandGlob(root, pattern string) ([]string, error) {
	var matches []string
	if !strings.Contains(pattern, "**") {
		found, err := fs.Glob(os.DirFS(root), pattern)
		matches = found
		if err != nil {
			return nil, err
		}
	} else if err := walkGlob(root, pattern, &matches); err != nil {
		return nil, err
	}
	kept := matches[:0]
	for _, m := range matches {
		if info, err := os.Stat(filepath.Join(root, m)); err != nil || !info.IsDir() {
			kept = append(kept, m)
		}
	}
	return kept, nil
}

func walkGlob(root, pattern string, matches *[]string) error {
	return filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, name)
		if err == nil && !d.IsDir() && globMatch(pattern, filepath.ToSlash(rel)) {
			*matches = append(*matches, filepath.ToSlash(rel))
		}
		return err
	})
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
