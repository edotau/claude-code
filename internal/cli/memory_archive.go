package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/verb"
)

func runMemoryArchive(ctx context.Context, args []string, streams verb.IO) int {
	var bf bankFlags
	fs := newBankFlagSet("memory archive", &bf)
	envFile := fs.String("env-file", "", "archive .env config file (default: <state>/memory/.env)")
	remote := fs.String("remote", "", "primary rclone remote override")
	cacheRemote := fs.String("cache-remote", "", "optional cache rclone remote override")
	minAge := fs.String("min-age", "", "minimum file age to offload (e.g. 14d, 24h, 0)")
	bundle := fs.Bool("bundle", true, "pack archive files into one .tar.zst bundle before upload")
	dryRun := fs.Bool("dry-run", false, "report candidates and targets without uploading or deleting")
	keepLocal := fs.Bool("keep-local", false, "upload without deleting local files in memory/archive")
	listMode := fs.Bool("list", false, "list archived bundles on the configured remote")
	restoreName := fs.String("restore", "", "restore one archived bundle or file into memory/archive")
	force := fs.Bool("force", false, "overwrite existing files when restoring an archive")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryArchiveLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "memory archive", pos, bf.format); code != -1 {
		return code
	}
	if *listMode && strings.TrimSpace(*restoreName) != "" {
		fmt.Fprintln(streams.Err, "claude-code memory archive: --list and --restore cannot be used together")
		return verb.ExitUsage
	}
	var bundleOverride *bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "bundle" {
			b := *bundle
			bundleOverride = &b
		}
	})
	dir, dbPath := resolveBankPaths(bf.bankDir, bf.dbPath)
	opts := bank.ArchiveOptions{
		BankDir: dir, DBPath: dbPath, EnvPath: *envFile, Remote: *remote, CacheRemote: *cacheRemote,
		MinAge: *minAge, Bundle: bundleOverride, DryRun: *dryRun, KeepLocal: *keepLocal, Force: *force,
	}
	return execMemoryArchive(ctx, opts, *listMode, strings.TrimSpace(*restoreName), bf.format, streams)
}

func execMemoryArchive(
	ctx context.Context,
	opts bank.ArchiveOptions,
	listMode bool,
	restoreName string,
	format string,
	streams verb.IO,
) int {
	switch {
	case listMode:
		rep, err := bank.ListArchives(ctx, opts)
		if err != nil {
			return verb.FailRuntime(streams, "memory archive", err)
		}
		if format == "json" {
			return verb.WriteJSONExit(streams, rep)
		}
		formatArchiveListText(streams.Out, rep)
	case restoreName != "":
		rep, err := bank.RestoreArchive(ctx, opts, restoreName)
		if err != nil {
			return verb.FailRuntime(streams, "memory archive", err)
		}
		if format == "json" {
			return verb.WriteJSONExit(streams, rep)
		}
		fmt.Fprintf(streams.Out, "restored %s from %s -> %s (extracted=%d skipped=%d)\n",
			rep.Name, rep.Source, rep.ArchiveDir, rep.Extracted, rep.Skipped)
	default:
		rep, err := bank.OffloadArchive(ctx, opts)
		if err != nil {
			return verb.FailRuntime(streams, "memory archive", err)
		}
		if format == "json" {
			return verb.WriteJSONExit(streams, rep)
		}
		formatArchiveOffloadText(streams.Out, rep)
	}
	return verb.ExitOK
}

func formatArchiveListText(w io.Writer, rep bank.ArchiveListReport) {
	fmt.Fprintf(w, "remote: %s  items: %d\n", rep.Remote, len(rep.Items))
	for _, it := range rep.Items {
		fmt.Fprintf(w, "  %s  %d bytes  %s\n", it.Name, it.Size, it.ModTime)
	}
}

func formatArchiveOffloadText(w io.Writer, rep bank.ArchiveReport) {
	mode := "offload"
	if rep.DryRun {
		mode = "dry-run"
	}
	if rep.Rotation.HandoffsRotated > 0 || rep.Rotation.HistorySectionsRotated > 0 {
		fmt.Fprintf(w, "  rotate: handoffs=%d (%d bytes) history_sections=%d\n",
			rep.Rotation.HandoffsRotated, rep.Rotation.HandoffsBytes, rep.Rotation.HistorySectionsRotated)
	}
	fmt.Fprintf(w, "%s %s -> %s (min-age=%s bundle=%t candidates=%d bytes=%d uploaded=%d removed=%d)\n",
		mode, rep.ArchiveDir, rep.Remote, rep.MinAge, rep.Bundle,
		rep.CandidateFiles, rep.CandidateBytes, rep.UploadedFiles, rep.RemovedLocal)
	if rep.BundleName != "" {
		fmt.Fprintf(w, "  bundle: %s (%d bytes)\n", rep.BundleName, rep.BundleBytes)
	}
}
