package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// planIndexes returns the codegraph, memory and guidance index steps; each step's path is what it fills.
func planIndexes(o Options) []Step {
	repo := paths.RepoName(paths.RepoRootOrDir(o.Root))
	return []Step{
		{Kind: KindIndex, Name: "codegraph", Path: filepath.Join(o.ConfigDir, "memory", codegraph.RepoMapSubdir, repo+".md"), Status: Install},
		{Kind: KindIndex, Name: "memory", Path: filepath.Join(o.ConfigDir, "state", "memory", "memory.db"), Status: Install},
		{Kind: KindIndex, Name: "guidance", Path: filepath.Join(o.ConfigDir, "state", "instruction", "guidance.db"), Status: Install},
	}
}

// buildIndex fills one index; an error is reported on the step, never raised past it.
func buildIndex(ctx context.Context, o Options, s *Step) error {
	switch s.Name {
	case "codegraph":
		return buildCodegraphIndex(ctx, o, s)
	case "memory":
		return buildMemoryIndex(ctx, o, s)
	default:
		return buildGuidanceIndex(ctx, o, s)
	}
}

// buildCodegraphIndex syncs the checkout's codegraph DB and updates memory/codegraph/<repo>.md when changed.
func buildCodegraphIndex(ctx context.Context, o Options, s *Step) error {
	memDir := filepath.Join(o.ConfigDir, "memory")
	m, err := codegraph.RenderRepoMap(ctx, filepath.Join(o.ConfigDir, "state"), memDir, o.Root)
	if err != nil {
		return err
	}
	changed, _, err := bank.WriteRepoMap(ctx, bank.RepoMapOptions{
		MemoryDir:   memDir,
		DBPath:      filepath.Join(o.ConfigDir, "state", "memory", "memory.db"),
		SkipReindex: true, // buildMemoryIndex runs immediately after and reindexes memory.db + MEMORY.md once
	}, m.NotePath, m.Content)
	if err != nil {
		return err
	}
	if !changed {
		s.Status = Unchanged
		return nil
	}
	s.Reason = fmt.Sprintf("%s (%d pkgs, %d files, %d symbols)", m.NotePath, m.Packages, m.Files, m.Symbols)
	return nil
}

// buildMemoryIndex initializes native memory layout, reindexes notes, migrates legacy indexes, and writes MEMORY.md.
func buildMemoryIndex(ctx context.Context, o Options, s *Step) (err error) {
	dir := filepath.Join(o.ConfigDir, "memory")
	envPath := bank.DefaultArchiveEnvPath(s.Path)
	if _, err := bank.InitArchiveEnv(envPath); err != nil {
		return err
	}
	archCfg, err := bank.LoadArchiveConfig(envPath, false)
	if err != nil {
		return err
	}
	initRes, err := bank.InitLayoutWithArchive(dir, archCfg.OffDiskEnabled())
	if err != nil {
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
	mig, err := store.MigrateIndices(ctx, bank.MigrateOptions{})
	if err != nil {
		return err
	}
	wrote, err := store.WriteIndex(ctx, bank.DefaultIndexRows)
	if err != nil {
		return err
	}
	if initRes.DirsCreated+initRes.FilesCreated == 0 && stats.Changed+stats.Moved+stats.Removed == 0 &&
		mig.EdgesAdded == 0 && mig.ScopesAdded == 0 && !wrote {
		s.Status = Unchanged
		return nil
	}
	s.Reason = formatMemoryStepReason(initRes, stats, mig, wrote)
	return nil
}

func formatMemoryStepReason(initRes bank.InitResult, stats bank.ReindexStats, mig bank.MigrateStats, wrote bool) string {
	reason := fmt.Sprintf("%d changed, %d moved, %d removed", stats.Changed, stats.Moved, stats.Removed)
	if initRes.DirsCreated > 0 || initRes.FilesCreated > 0 {
		reason = fmt.Sprintf("init +%d dirs +%d files; %s", initRes.DirsCreated, initRes.FilesCreated, reason)
	}
	if mig.EdgesAdded > 0 || mig.ScopesAdded > 0 {
		reason += fmt.Sprintf("; migrated +%d edges, +%d scopes", mig.EdgesAdded, mig.ScopesAdded)
	}
	if wrote {
		reason += "; MEMORY.md written"
	}
	return reason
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
