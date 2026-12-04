package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// NewIndexVerb returns the top-level "index" verb backed by internal/tools/instruction.
func NewIndexVerb() Verb {
	return Verb{
		Name:    "index",
		Summary: "build and search the section-level instruction index",
		Run:     runIndex,
	}
}

var indexValueFlags = []string{"root", "db", "manifest", "format", "path", "command", "max-bytes"}

func runIndex(ctx context.Context, args []string, streams IO) int {
	sub, rest, help := extractSubcommand(args, indexValueFlags)
	if sub == "" {
		if help {
			paintUsage(streams.Out, printIndexUsage)
			return ExitOK
		}
		paintUsage(streams.Err, printIndexUsage)
		return ExitUsage
	}
	switch sub {
	case "help":
		paintUsage(streams.Out, printIndexUsage)
		return ExitOK
	case "build":
		return runIndexBuild(ctx, rest, streams)
	case "search":
		return runIndexSearch(ctx, rest, streams)
	default:
		fmt.Fprintf(streams.Err, "claude-code index: unknown subcommand %q\n\n", sub)
		paintUsage(streams.Err, printIndexUsage)
		return ExitUsage
	}
}

func resolveIndexDefaults(rootFlag, dbFlag, manifestFlag string) (string, string, instruction.Manifest, error) {
	root := resolveRepoRoot(rootFlag)
	if rootFlag == "" {
		if _, err := os.Stat(filepath.Join(root, "CLAUDE.md")); err != nil {
			if cfg := paths.ConfigDir(); cfg != "" {
				if _, cfgErr := os.Stat(filepath.Join(cfg, "CLAUDE.md")); cfgErr == nil {
					root = cfg
				}
			}
		}
	}
	dbPath := dbFlag
	if dbPath == "" {
		dbPath = filepath.Join(paths.StateDir(), "instruction", "guidance.db")
	}
	manifest, err := loadInstructionManifest(root, manifestFlag)
	return root, dbPath, manifest, err
}

func loadInstructionManifest(root, manifestFlag string) (instruction.Manifest, error) {
	if manifestFlag != "" {
		return instruction.LoadManifest(manifestFlag)
	}
	candidate := filepath.Join(root, "rules", "manifest.json")
	m, err := instruction.LoadManifest(candidate)
	if err == nil {
		return m, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return instruction.DefaultManifest(), nil
	}
	return instruction.DefaultManifest(), nil
}

func runIndexBuild(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("index build", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var rootFlag, dbFlag, manifestFlag, format string
	fs.StringVar(&rootFlag, "root", "", "instruction corpus root directory")
	fs.StringVar(&dbFlag, "db", "", "instruction sqlite database path")
	fs.StringVar(&manifestFlag, "manifest", "", "instruction manifest.json path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code index build [--root <dir>] [--db <path>] [--manifest <path>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code index build: unexpected arguments or invalid --format")
		return ExitUsage
	}
	root, dbPath, manifest, err := resolveIndexDefaults(rootFlag, dbFlag, manifestFlag)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return ExitRuntime
	}
	return execIndexBuild(ctx, root, dbPath, manifest, format, streams)
}

func execIndexBuild(
	ctx context.Context,
	root, dbPath string,
	manifest instruction.Manifest,
	format string,
	streams IO,
) int {
	idx, err := instruction.Open(ctx, root, dbPath, manifest)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = idx.Close() }()

	stats, err := idx.Build(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return ExitRuntime
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{
			"files":      stats.Files,
			"sections":   stats.Sections,
			"read":       stats.Read,
			"unchanged":  stats.Unchanged,
			"removed":    stats.Removed,
			"elapsed_ns": stats.Elapsed,
		})
	}
	fmt.Fprintf(streams.Out, "files: %d  sections: %d  read: %d  unchanged: %d  removed: %d\n",
		stats.Files, stats.Sections, stats.Read, stats.Unchanged, stats.Removed)
	return ExitOK
}

type indexSearchFlags struct {
	rootFlag     string
	dbFlag       string
	manifestFlag string
	paths        multiStringFlag
	command      string
	maxBytes     int
	format       string
}

func runIndexSearch(ctx context.Context, args []string, streams IO) int {
	var sf indexSearchFlags
	fs := newIndexSearchFlagSet(&sf)
	pos, code := parseFlags(fs, args, streams, printIndexSearchUsage)
	if code != -1 {
		return code
	}
	if (sf.format != "text" && sf.format != "json") || sf.maxBytes < 0 {
		paintUsage(streams.Err, printIndexSearchUsage)
		return ExitUsage
	}
	if len(pos) == 0 && len(sf.paths) == 0 && sf.command == "" {
		fmt.Fprintln(streams.Err, "claude-code index search: require <query...>, --path, or --command")
		return ExitUsage
	}
	root, dbPath, manifest, err := resolveIndexDefaults(sf.rootFlag, sf.dbFlag, sf.manifestFlag)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index search: %v\n", err)
		return ExitRuntime
	}
	return execIndexSearch(ctx, root, dbPath, manifest, pos, sf, streams)
}

func newIndexSearchFlagSet(sf *indexSearchFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("index search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&sf.rootFlag, "root", "", "instruction corpus root directory")
	fs.StringVar(&sf.dbFlag, "db", "", "instruction sqlite database path")
	fs.StringVar(&sf.manifestFlag, "manifest", "", "instruction manifest.json path")
	fs.Var(&sf.paths, "path", "active file path for path-scoped matching (repeatable)")
	fs.StringVar(&sf.command, "command", "", "shell command for trigger matching")
	fs.IntVar(&sf.maxBytes, "max-bytes", 0, "maximum byte budget (0 = manifest default)")
	fs.StringVar(&sf.format, "format", "text", "output format (text|json)")
	return fs
}

func execIndexSearch(
	ctx context.Context,
	root, dbPath string,
	manifest instruction.Manifest,
	pos []string,
	sf indexSearchFlags,
	streams IO,
) int {
	idx, err := openSearchIndex(ctx, root, dbPath, manifest)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index search: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = idx.Close() }()

	req := instruction.Request{
		For:     instruction.ForSearch,
		Text:    strings.Join(pos, " "),
		Paths:   sf.paths,
		Command: sf.command,
		Workdir: root,
	}
	if sf.maxBytes > 0 {
		req.Budget = &instruction.Budget{Bytes: sf.maxBytes}
	}
	res, err := idx.Select(ctx, req)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index search: %v\n", err)
		return ExitRuntime
	}
	if sf.format == "json" {
		return writeJSONExit(streams, res)
	}
	formatIndexSearchText(streams.Out, res)
	return ExitOK
}

func openSearchIndex(ctx context.Context, root, dbPath string, manifest instruction.Manifest) (*instruction.Index, error) {
	if idx, err := instruction.OpenReadOnly(ctx, dbPath, manifest); err == nil {
		return idx, nil
	}
	idx, err := instruction.Open(ctx, root, dbPath, manifest)
	if err != nil {
		return nil, err
	}
	if _, err := idx.Build(ctx); err != nil {
		_ = idx.Close()
		return nil, err
	}
	return idx, nil
}

func formatIndexSearchText(w io.Writer, res instruction.Result) {
	fmt.Fprintf(w, "hits: %d  used_bytes: %d / %d\n", len(res.Hits), res.UsedBytes, res.Budget.Bytes)
	if len(res.Hits) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, h := range res.Hits {
		cut := ""
		if h.Cut {
			cut = " [cut]"
		}
		line := fmt.Sprintf("  %d. [%.2f] %s (%s)%s", h.Rank, h.Score, h.Section.ID, h.Reason, cut)
		fmt.Fprintln(w, truncate80(line, 80))
	}
}

func printIndexUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code index <subcommand> [flags] [args]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  build        parse and index CLAUDE.md, rules/*.md, and skills/*/SKILL.md")
	fmt.Fprintln(w, "  search       select and rank instruction sections within a byte budget")
}

func printIndexSearchUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code index search <query...> [--path <file>] [--command <cmd>]")
	fmt.Fprintln(w, "       [--max-bytes N] [--root <dir>] [--db <path>] [--manifest <path>] [--format text|json]")
}
