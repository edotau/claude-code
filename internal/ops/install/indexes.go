package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// planIndexes returns the memory and guidance index steps; each step's path is the database it fills.
func planIndexes(o Options) []Step {
	return []Step{
		{Kind: KindIndex, Name: "memory", Path: filepath.Join(o.ConfigDir, "state", "memory", "memory.db"), Status: Install},
		{Kind: KindIndex, Name: "guidance", Path: filepath.Join(o.ConfigDir, "state", "instruction", "guidance.db"), Status: Install},
	}
}

// buildIndex fills one index; an error is reported on the step, never raised past it.
func buildIndex(ctx context.Context, o Options, s *Step) error {
	if s.Name == "memory" {
		return buildMemoryIndex(ctx, o, s)
	}
	return buildGuidanceIndex(ctx, o, s)
}

// buildMemoryIndex reindexes the notes (an absent directory is created empty) and rewrites MEMORY.md if it changed.
func buildMemoryIndex(ctx context.Context, o Options, s *Step) (err error) {
	dir := filepath.Join(o.ConfigDir, "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	store, err := bank.Open(ctx, dir, s.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	stats, err := store.Reindex(ctx)
	if err != nil {
		return err
	}
	if stats.Busy {
		s.Status, s.Reason = Skipped, "another writer holds the memory bank; run claude-code memory reindex later"
		return nil
	}
	wrote, err := store.WriteIndex(ctx, bank.DefaultIndexRows)
	if err != nil {
		return err
	}
	if stats.Changed+stats.Moved+stats.Removed == 0 && !wrote {
		s.Status = Unchanged
		return nil
	}
	s.Reason = fmt.Sprintf("%d changed, %d moved, %d removed", stats.Changed, stats.Moved, stats.Removed)
	if wrote {
		s.Reason += "; MEMORY.md written"
	}
	return nil
}

// buildGuidanceIndex indexes the checkout's rules; a manifest that is absent means the default one.
func buildGuidanceIndex(ctx context.Context, o Options, s *Step) (err error) {
	manifest, err := instruction.LoadManifest(filepath.Join(o.Root, "rules", "manifest.json"))
	if errors.Is(err, os.ErrNotExist) {
		manifest, err = instruction.DefaultManifest(), nil
	}
	if err != nil {
		return err
	}
	idx, err := instruction.Open(ctx, o.Root, s.Path, manifest)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	stats, err := idx.Build(ctx)
	if err != nil {
		return err
	}
	if stats.Read == 0 && stats.Removed == 0 {
		s.Status = Unchanged
		return nil
	}
	s.Reason = fmt.Sprintf("%d files, %d sections; %d read, %d removed", stats.Files, stats.Sections, stats.Read, stats.Removed)
	return nil
}
