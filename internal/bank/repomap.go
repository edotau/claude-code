package bank

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// RepoMapOptions configures persisting a rendered codegraph map note into the memory bank.
type RepoMapOptions struct {
	MemoryDir   string
	DBPath      string
	SkipReindex bool // skip Reindex/WriteIndex when the caller runs it next (e.g. install)
}

// RepoMapSyncResult describes one repo's codegraph-to-memory sync.
type RepoMapSyncResult struct {
	Repo       string `json:"repo"`
	Root       string `json:"root"`
	NotePath   string `json:"note_path"`
	Changed    bool   `json:"changed"`
	Indexed    bool   `json:"indexed"`
	UsedLayers bool   `json:"used_layers"`
	Files      int    `json:"files"`
	Packages   int    `json:"packages"`
	Symbols    int    `json:"symbols"`
}

// WriteRepoMap writes relPath inside the memory bank when content changed and optionally reindexes memory.db.
func WriteRepoMap(ctx context.Context, opts RepoMapOptions, relPath string, content []byte) (changed, indexed bool, err error) {
	if relPath == "" {
		return false, false, nil
	}
	defMem, defDB := DefaultPaths()
	if opts.MemoryDir == "" {
		opts.MemoryDir = defMem
	}
	if opts.DBPath == "" {
		opts.DBPath = defDB
	}
	absPath := filepath.Join(opts.MemoryDir, filepath.FromSlash(relPath))
	changed, err = writeRepoMapIfChanged(absPath, content)
	if err != nil {
		return false, false, fmt.Errorf("codegraph write %s: %w", relPath, err)
	}
	if opts.SkipReindex {
		return changed, false, nil
	}
	indexed, err = reindexRepoMap(ctx, opts, relPath, changed)
	return changed, indexed, err
}

func writeRepoMapIfChanged(path string, content []byte) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && fsx.SHA256Bytes(existing) == fsx.SHA256Bytes(content) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := fsx.WriteAtomic(path, content, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func reindexRepoMap(ctx context.Context, opts RepoMapOptions, relPath string, changed bool) (bool, error) {
	if err := os.MkdirAll(opts.MemoryDir, 0o755); err != nil {
		return false, err
	}
	store, err := Open(ctx, opts.MemoryDir, opts.DBPath)
	if err != nil {
		return false, fmt.Errorf("codegraph open bank: %w", err)
	}
	defer func() { _ = store.Close() }()
	known, err := store.KnownNote(ctx, relPath)
	if err != nil {
		return false, err
	}
	if !changed && known {
		return false, nil
	}
	stats, err := store.Reindex(ctx)
	if err != nil || stats.Busy {
		return false, err
	}
	_, err = store.WriteIndex(ctx, DefaultIndexRows)
	return true, err
}
