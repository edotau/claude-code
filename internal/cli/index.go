package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/ops/templates"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/instruction"
	"github.com/edotau/claude-code/internal/verb"
)

// NewIndexVerb returns the top-level "index" verb backed by internal/tools/instruction.
func NewIndexVerb() verb.Verb {
	return verb.FromSpec("build and search the section-level instruction index", indexSpec)
}

var indexValueFlags = []string{
	"root", "db", "manifest", "format", "path", "command", "max-bytes", "projects", "sessions", "samples",
}

func indexSpec() verb.Spec {
	return verb.Spec{
		Name:       "index",
		ValueFlags: indexValueFlags,
		Commands: []verb.Command{
			{Name: "build", Group: "INDEX", Summary: "parse and index the files the manifest sources name", Run: runIndexBuild},
			{Name: "relays", Group: "INDEX", Summary: "write or check the agents/*.md forwarding wrappers, rendered from one prompt", Run: runIndexRelays},
			{Name: "replay", Group: "INDEX", Summary: "compare recall trigger policies on recorded prompts; report-only", Run: runIndexReplay},
			{Name: "scan", Group: "INDEX", Summary: "write or check docs/reference/scan.md, rendered from the deny list and settings.json", Run: runIndexScan},
			{Name: "search", Group: "INDEX", Summary: "select and rank instruction sections within a byte budget", Run: runIndexSearch},
			{Name: "templates", Group: "INDEX", Summary: "write or check docs/templates/*.md, rendered from the Go types", Run: runIndexTemplates},
		},
	}
}

func runIndexTemplates(_ context.Context, args []string, streams verb.IO) int {
	return runGenerated(generatedDocs{
		verb: "index templates", label: "templates", dir: filepath.Join("docs", "templates"),
		render: func() ([]templates.File, error) { return templates.Render(), nil },
	}, args, streams)
}

func runIndexRelays(_ context.Context, args []string, streams verb.IO) int {
	return runGenerated(generatedDocs{
		verb: "index relays", label: "relays", dir: "agents",
		render: func() ([]templates.File, error) { return templates.Relays(), nil },
	}, args, streams)
}

func runIndexScan(_ context.Context, args []string, streams verb.IO) int {
	return runGenerated(generatedDocs{
		verb: "index scan", label: "scan index", dir: filepath.Join("docs", "reference"),
		render: func() ([]templates.File, error) {
			file, err := templates.ScanIndex(paths.ConfigDir())
			return []templates.File{file}, err
		},
	}, args, streams)
}

// generatedDocs is one set of files rendered from the harness's own data into a folder of the repository.
type generatedDocs struct {
	verb, label, dir string
	render           func() ([]templates.File, error)
}

// runGenerated writes the rendered files with --write, else reports drift and exits 0 (R40).
func runGenerated(docs generatedDocs, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet(docs.verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var root, format string
	var write, check bool
	fs.StringVar(&root, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	fs.BoolVar(&write, "write", false, "write changed files")
	fs.BoolVar(&check, "check", false, "report drift (default)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) != 0 || (write && check) || (format != "text" && format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	files, err := docs.render()
	if err != nil {
		return verb.FailRuntime(streams, docs.verb, err)
	}
	dir := filepath.Join(paths.RepoRootOrDir(root), docs.dir)
	if write {
		return writeGenerated(docs, dir, files, format, streams)
	}
	drift := templates.Check(dir, files)
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"files": len(files), "drift": drift})
	}
	for _, d := range drift {
		fmt.Fprintf(streams.Out, "drift: %s/%s: %s\n", docs.dir, d.Name, d.Reason)
	}
	if len(drift) == 0 {
		fmt.Fprintf(streams.Out, "%s: %d files, no drift\n", docs.label, len(files))
	}
	return verb.ExitOK
}

func writeGenerated(docs generatedDocs, dir string, files []templates.File, format string, streams verb.IO) int {
	changed, err := templates.Write(dir, files)
	if format == "json" {
		if err != nil {
			return verb.FailRuntime(streams, docs.verb, err)
		}
		return verb.WriteJSONExit(streams, map[string]any{"changed": changed})
	}
	for _, name := range changed {
		fmt.Fprintf(streams.Out, "wrote: %s/%s\n", docs.dir, name)
	}
	if err != nil {
		return verb.FailRuntime(streams, docs.verb, err)
	}
	if len(changed) == 0 {
		fmt.Fprintf(streams.Out, "%s: nothing changed\n", docs.label)
	}
	return verb.ExitOK
}

func runIndexBuild(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("index build", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var rootFlag, dbFlag, manifestFlag, format string
	fs.StringVar(&rootFlag, "root", "", "instruction corpus root directory")
	fs.StringVar(&dbFlag, "db", "", "instruction sqlite database path")
	fs.StringVar(&manifestFlag, "manifest", "", "instruction manifest.json path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code index build [--root <dir>] [--db <path>] [--manifest <path>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code index build: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	root, dbPath, manifest, err := instruction.ResolveDefaults(rootFlag, dbFlag, manifestFlag)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return verb.ExitRuntime
	}
	return execIndexBuild(ctx, root, dbPath, manifest, format, streams)
}

func execIndexBuild(
	ctx context.Context,
	root, dbPath string,
	manifest instruction.Manifest,
	format string,
	streams verb.IO,
) int {
	idx, err := instruction.Open(ctx, root, dbPath, manifest)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = idx.Close() }()

	stats, err := idx.Build(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index build: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{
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
	return verb.ExitOK
}

type indexSearchFlags struct {
	rootFlag     string
	dbFlag       string
	manifestFlag string
	paths        verb.MultiStringFlag
	command      string
	maxBytes     int
	format       string
}

func runIndexSearch(ctx context.Context, args []string, streams verb.IO) int {
	var sf indexSearchFlags
	fs := newIndexSearchFlagSet(&sf)
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<query...>"))
	if code != -1 {
		return code
	}
	if (sf.format != "text" && sf.format != "json") || sf.maxBytes < 0 {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<query...>"))
		return verb.ExitUsage
	}
	if len(pos) == 0 && len(sf.paths) == 0 && sf.command == "" {
		fmt.Fprintln(streams.Err, "claude-code index search: require <query...>, --path, or --command")
		return verb.ExitUsage
	}
	root, dbPath, manifest, err := instruction.ResolveDefaults(sf.rootFlag, sf.dbFlag, sf.manifestFlag)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index search: %v\n", err)
		return verb.ExitRuntime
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
	streams verb.IO,
) int {
	idx, err := openSearchIndex(ctx, root, dbPath, manifest)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code index search: %v\n", err)
		return verb.ExitRuntime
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
		return verb.ExitRuntime
	}
	if sf.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatIndexSearchText(streams.Out, res)
	return verb.ExitOK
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
		fmt.Fprintln(w, textx.Truncate(line, 80))
	}
}
