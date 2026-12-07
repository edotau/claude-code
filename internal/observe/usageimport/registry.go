package usageimport

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/edotau/claude-code/internal/core/meter"
)

// SyncStats summarizes the files and rows processed by a SyncAll run.
type SyncStats struct {
	FilesScanned int `json:"files_scanned"`
	FilesUpdated int `json:"files_updated"`
	RowsImported int `json:"rows_imported"`
	Skipped      int `json:"skipped"`
}

// DefaultNormalizers returns all seven vendor and wire usage normalizers in canonical order.
func DefaultNormalizers() []Normalizer {
	return []Normalizer{
		NewWireNormalizer(),
		NewClaudeNormalizer(),
		NewCodexNormalizer(),
		NewCopilotNormalizer(),
		NewGeminiNormalizer(),
		NewOpencodeNormalizer(),
		NewPiNormalizer(),
	}
}

// NormalizerByName looks up one of the default normalizers by its canonical Name().
func NormalizerByName(name string) (Normalizer, bool) {
	for _, n := range DefaultNormalizers() {
		if n.Name() == name {
			return n, true
		}
	}
	return nil, false
}

// SyncAll discovers and incrementally parses files across norms, invoking save for each updated file.
func SyncAll(
	ctx context.Context,
	norms []Normalizer,
	getCursor func(path string) Cursor,
	save func(rows []meter.UsageRow, c Cursor) error,
) (SyncStats, error) {
	if norms == nil {
		norms = DefaultNormalizers()
	}
	sessions := LoadSessionIndex("")
	var stats SyncStats
	for _, norm := range norms {
		if norm == nil {
			continue
		}
		if err := syncNormalizer(ctx, norm, sessions, getCursor, save, &stats); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func syncNormalizer(
	ctx context.Context,
	norm Normalizer,
	sessions SessionIndex,
	getCursor func(path string) Cursor,
	save func(rows []meter.UsageRow, c Cursor) error,
	stats *SyncStats,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	files, err := norm.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover %s: %w", norm.Name(), err)
	}
	for _, path := range files {
		if err := syncOneFile(ctx, norm, sessions, path, getCursor, save, stats); err != nil {
			return err
		}
	}
	return nil
}

func syncOneFile(
	ctx context.Context,
	norm Normalizer,
	sessions SessionIndex,
	path string,
	getCursor func(path string) Cursor,
	save func(rows []meter.UsageRow, c Cursor) error,
	stats *SyncStats,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	stats.FilesScanned++
	var cur Cursor
	if getCursor != nil {
		cur = getCursor(path)
	}
	mtimeNS := info.ModTime().UnixNano()
	if cur.Offset == info.Size() && cur.MtimeNS == mtimeNS && mtimeNS != 0 {
		return nil
	}
	res, err := norm.ParseFile(ctx, path, cur.Offset)
	if err != nil {
		return fmt.Errorf("parse %s %q: %w", norm.Name(), path, err)
	}
	for i := range res.Rows {
		sessions.Apply(&res.Rows[i])
	}
	stats.Skipped += res.Skipped
	next := Cursor{Path: path, Offset: res.NextOffset, MtimeNS: res.MtimeNS}
	if len(res.Rows) == 0 && next.Offset == cur.Offset && next.MtimeNS == cur.MtimeNS {
		return nil
	}
	if save != nil {
		if err := save(res.Rows, next); err != nil {
			return fmt.Errorf("save %s %q: %w", norm.Name(), path, err)
		}
	}
	stats.FilesUpdated++
	stats.RowsImported += len(res.Rows)
	return nil
}
