package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

// NewMemoryVerb returns the top-level "memory" verb backed by internal/bank.
func NewMemoryVerb() Verb {
	return Verb{
		Name:    "memory",
		Summary: "reindex, recall, and audit the Markdown memory bank",
		Run:     runMemory,
	}
}

var memoryValueFlags = []string{
	"bank", "db", "format", "repo", "project", "path", "limit", "max-bytes", "root", "max-rows",
}

type memorySubHandler func(ctx context.Context, args []string, streams IO) int

var memorySubcommands = map[string]memorySubHandler{
	"reindex": runMemoryReindex,
	"recall":  runMemoryRecall,
	"stale":   runMemoryStale,
	"index":   runMemoryIndex,
}

func runMemory(ctx context.Context, args []string, streams IO) int {
	sub, rest, help := extractSubcommand(args, memoryValueFlags)
	if sub == "" {
		if help {
			printMemoryUsage(streams.Out)
			return ExitOK
		}
		printMemoryUsage(streams.Err)
		return ExitUsage
	}
	if sub == "help" {
		printMemoryUsage(streams.Out)
		return ExitOK
	}
	fn, ok := memorySubcommands[sub]
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code memory: unknown subcommand %q\n\n", sub)
		printMemoryUsage(streams.Err)
		return ExitUsage
	}
	return fn(ctx, rest, streams)
}

func resolveBankPaths(bankFlag, dbFlag string) (string, string) {
	dir, dbPath := bank.DefaultPaths()
	if bankFlag != "" {
		dir = bankFlag
	}
	if dbFlag != "" {
		dbPath = dbFlag
	}
	return dir, dbPath
}

func openBank(ctx context.Context, bankFlag, dbFlag string) (*bank.Store, error) {
	dir, dbPath := resolveBankPaths(bankFlag, dbFlag)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create bank directory %q: %w", dir, err)
	}
	return bank.Open(ctx, dir, dbPath)
}

func runMemoryReindex(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("memory reindex", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, format string
	writeIndex := true
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.BoolVar(&writeIndex, "write-index", true, "write MEMORY.md index")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code memory reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory reindex: unexpected arguments or invalid --format")
		return ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return execMemoryReindex(ctx, store, writeIndex, format, streams)
}

func execMemoryReindex(ctx context.Context, store *bank.Store, writeIndex bool, format string, streams IO) int {
	stats, err := store.Reindex(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
		return ExitRuntime
	}
	var indexChanged bool
	if writeIndex {
		if indexChanged, err = store.WriteIndex(ctx, 0); err != nil {
			fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
			return ExitRuntime
		}
	}
	unchanged := max(0, stats.Scanned-stats.Changed)
	if format == "json" {
		return writeJSONExit(streams, map[string]any{
			"scanned":       stats.Scanned,
			"indexed":       stats.Changed,
			"unchanged":     unchanged,
			"moved":         stats.Moved,
			"removed":       stats.Removed,
			"index_written": indexChanged,
			"elapsed_ns":    stats.Elapsed,
		})
	}
	fmt.Fprintf(streams.Out, "indexed: %d  unchanged: %d  moved: %d  removed: %d\n",
		stats.Changed, unchanged, stats.Moved, stats.Removed)
	return ExitOK
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }

func (m *multiStringFlag) Set(val string) error {
	for part := range strings.SplitSeq(val, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*m = append(*m, trimmed)
		}
	}
	return nil
}

type recallFlags struct {
	bankDir      string
	dbPath       string
	repo         string
	project      string
	paths        multiStringFlag
	limit        int
	maxBytes     int
	includeStale bool
	format       string
}

func runMemoryRecall(ctx context.Context, args []string, streams IO) int {
	var rf recallFlags
	fs := newRecallFlagSet(&rf)
	pos, code := parseFlags(fs, args, streams, printMemoryRecallUsage)
	if code != -1 {
		return code
	}
	if (rf.format != "text" && rf.format != "json") || rf.limit < 0 || rf.maxBytes < 0 {
		printMemoryRecallUsage(streams.Err)
		return ExitUsage
	}
	store, err := openBank(ctx, rf.bankDir, rf.dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory recall: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	req := memo.RecallRequest{
		Query:        strings.Join(pos, " "),
		Repo:         rf.repo,
		Project:      rf.project,
		ActivePaths:  rf.paths,
		Limit:        rf.limit,
		MaxBytes:     rf.maxBytes,
		IncludeStale: rf.includeStale,
	}
	res, err := store.Recall(ctx, req)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory recall: %v\n", err)
		return ExitRuntime
	}
	if rf.format == "json" {
		return writeJSONExit(streams, res)
	}
	formatRecallText(streams.Out, res)
	return ExitOK
}

func newRecallFlagSet(rf *recallFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("memory recall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&rf.bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&rf.dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&rf.repo, "repo", "", "filter or boost by repository name")
	fs.StringVar(&rf.project, "project", "", "filter or boost by project name")
	fs.Var(&rf.paths, "path", "active file path for code-link recall (repeatable)")
	fs.IntVar(&rf.limit, "limit", 5, "maximum hits returned")
	fs.IntVar(&rf.maxBytes, "max-bytes", 0, "maximum byte budget across hits (0 = unlimited)")
	fs.BoolVar(&rf.includeStale, "include-stale", false, "include notes with stale code citations")
	fs.StringVar(&rf.format, "format", "text", "output format (text|json)")
	return fs
}

func formatRecallText(w io.Writer, res memo.RecallResult) {
	if len(res.Hits) == 0 {
		fmt.Fprintln(w, "none")
		formatNotes(w, res.Notes)
		return
	}
	for i, h := range res.Hits {
		line := fmt.Sprintf("%d. [%.4f] %s  %s", i+1, h.Score, h.Path, h.Name)
		fmt.Fprintln(w, truncate80(line, 80))
		detail := h.Description
		if h.Snippet != "" {
			detail = h.Snippet
		}
		if detail != "" {
			fmt.Fprintf(w, "   %s\n", truncate80(detail, 76))
		}
	}
	formatNotes(w, res.Notes)
}

func runMemoryStale(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("memory stale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, rootFlag, format string
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&rootFlag, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code memory stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory stale: unexpected arguments or invalid --format")
		return ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory stale: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	svc := codegraph.NewService(paths.StateDir())
	stale, err := store.CheckStale(ctx, svc, resolveRepoRoot(rootFlag))
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory stale: %v\n", err)
		return ExitRuntime
	}
	return renderStaleLinks(streams, stale, format)
}

func renderStaleLinks(streams IO, stale []memo.StaleLink, format string) int {
	if format == "json" {
		if stale == nil {
			stale = []memo.StaleLink{}
		}
		return writeJSONExit(streams, stale)
	}
	if len(stale) == 0 {
		fmt.Fprintln(streams.Out, "none")
		return ExitOK
	}
	for _, s := range stale {
		loc := s.Path
		if s.Line > 0 {
			loc = fmt.Sprintf("%s:%d", s.Path, s.Line)
		}
		line := fmt.Sprintf("%s  %s  (%s)", loc, s.Ref.String(), s.Reason)
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

func runMemoryIndex(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("memory index", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, format string
	var writeFlag bool
	var maxRows int
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.BoolVar(&writeFlag, "write", false, "write rendered MEMORY.md to bank directory")
	fs.IntVar(&maxRows, "max-rows", 0, "maximum pointer rows in MEMORY.md (0 = all)")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code memory index [--write] [--bank <dir>] [--db <path>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory index: unexpected arguments or invalid --format")
		return ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return execMemoryIndex(ctx, store, writeFlag, maxRows, format, streams)
}

func execMemoryIndex(
	ctx context.Context,
	store *bank.Store,
	writeFlag bool,
	maxRows int,
	format string,
	streams IO,
) int {
	if writeFlag {
		changed, err := store.WriteIndex(ctx, maxRows)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
			return ExitRuntime
		}
		if format == "json" {
			return writeJSONExit(streams, map[string]any{"file": bank.IndexFile, "changed": changed})
		}
		if changed {
			fmt.Fprintf(streams.Out, "updated %s\n", bank.IndexFile)
		} else {
			fmt.Fprintf(streams.Out, "%s unchanged\n", bank.IndexFile)
		}
		return ExitOK
	}
	idx, err := store.Index(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
		return ExitRuntime
	}
	if format == "json" {
		return writeJSONExit(streams, idx)
	}
	writeLine(streams.Out, bank.RenderIndex(idx, maxRows))
	return ExitOK
}

func printMemoryUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code memory <subcommand> [flags] [args]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  reindex      scan notes directory and update memory.db + MEMORY.md")
	fmt.Fprintln(w, "  recall       search and rank notes by lexical, code-link, and scope signals")
	fmt.Fprintln(w, "  stale        report stale code and note citations against the code graph")
	fmt.Fprintln(w, "  index        render or write the repo-sectioned MEMORY.md index")
}

func printMemoryRecallUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code memory recall [query...] [--repo R] [--project P] [--path P]...")
	fmt.Fprintln(w, "       [--limit N] [--max-bytes N] [--include-stale] [--format text|json]")
}
