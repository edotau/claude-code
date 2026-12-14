package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/dbsqlx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/verb"
)

// NewMemoryVerb returns the top-level "memory" verb backed by internal/bank.
func NewMemoryVerb() verb.Verb {
	return verb.FromSpec("reindex, recall, and audit the Markdown memory bank", memorySpec)
}

var memoryValueFlags = []string{
	"bank", "db", "file", "format", "repo", "project", "category", "into", "path", "limit", "max-bytes", "root", "cwd",
	"trigger", "max-rows", "name", "type", "about", "description", "env-file", "min-age", "remote", "cache-remote",
	"restore",
}

func memorySpec() verb.Spec {
	return verb.Spec{
		Name:       "memory",
		ValueFlags: memoryValueFlags,
		Commands: []verb.Command{
			{Name: "meditate", Group: "AUDIT", Summary: "report duplicate, stale and MEMORY.md overflow candidates", Run: runMemoryMeditate},
			{Name: "stale", Group: "AUDIT", Summary: "report stale code and note citations against the code graph", Run: runMemoryStale},
			{Name: "graph", Group: "INDEX", Summary: "sync a repo's codegraph map into memory/codegraph/<repo>.md and reindex", Run: runMemoryGraph},
			{Name: "index", Group: "INDEX", Summary: "render or write the repo-sectioned MEMORY.md index", Run: runMemoryIndex},
			{Name: "init", Group: "INDEX", Summary: "bootstrap the native memory layout, archive .env, codegraph map, memory.db and MEMORY.md", Run: runMemoryInit},
			{Name: "migrate", Group: "INDEX", Summary: "build memory graph edges and scopes from existing index files", Run: runMemoryMigrate},
			{Name: "reindex", Group: "INDEX", Summary: "scan the notes directory and update memory.db and MEMORY.md", Run: runMemoryReindex},
			{Name: "update", Group: "INDEX", Summary: "reindex, rewrite MEMORY.md and report stale citations", Run: runMemoryUpdate},
			{Name: "archive", Group: "NOTES", Summary: "offload, list or restore memory/archive bundles via rclone", Run: runMemoryArchive},
			{Name: "handoff", Group: "NOTES", Summary: "list, close or address plan handoffs (list|done|targets)", Run: runMemoryHandoff},
			{Name: "recall", Group: "NOTES", Summary: "search and rank notes by lexical, code-link and scope signals", Run: runMemoryRecall},
			{Name: "remember", Group: "NOTES", Summary: "save a note and reindex", Run: runMemoryRemember},
			{Name: "search", Group: "NOTES", Summary: "ranked note search", Run: runMemorySearch},
		},
		Flags: []verb.HelpRow{
			{Name: "--bank", Summary: "memory bank directory"},
			{Name: "--db", Summary: "memory database path"},
			{Name: "--format", Summary: "output format: text or json"},
		},
	}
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
	store, err := bank.Open(ctx, dir, dbPath)
	if err != nil {
		return nil, err
	}
	stateDir := paths.StateDir()
	if ep, active, _ := proc.JevGuard(stateDir, "remember"); active {
		if jc, jErr := jev.NewClient(ep, 1200*time.Millisecond); jErr == nil {
			store.SetJev(jc.WithSkip(func() error {
				if _, ok, reason := proc.JevGuard(stateDir, "remember"); !ok {
					return fmt.Errorf("jev: %s", reason)
				}
				return nil
			}))
		}
	}
	if tbl, sErr := semroute.Shared(semroute.DefaultPath(stateDir)); sErr == nil {
		store.SetSemroute(tbl)
	}
	return store, nil
}

func runMemoryReindex(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory reindex", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, format string
	writeIndex := true
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.BoolVar(&writeIndex, "write-index", true, "write MEMORY.md index")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code memory reindex [--bank <dir>] [--db <path>] [--write-index] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory reindex: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return execMemoryReindex(ctx, store, writeIndex, format, streams)
}

func execMemoryReindex(ctx context.Context, store *bank.Store, writeIndex bool, format string, streams verb.IO) int {
	stats, err := store.Reindex(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
		return verb.ExitRuntime
	}
	var indexChanged bool
	if writeIndex {
		if indexChanged, err = store.WriteIndex(ctx, bank.DefaultIndexRows); err != nil {
			fmt.Fprintf(streams.Err, "claude-code memory reindex: %v\n", err)
			return verb.ExitRuntime
		}
	}
	unchanged := max(0, stats.Scanned-stats.Changed)
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{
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
	return verb.ExitOK
}

type recallFlags struct {
	bankDir      string
	dbPath       string
	repo         string
	project      string
	category     string
	root         string
	paths        verb.MultiStringFlag
	limit        int
	maxBytes     int
	includeStale bool
	withGraph    bool
	withSemantic bool
	format       string
}

func runMemoryRecall(ctx context.Context, args []string, streams verb.IO) int {
	rf, req, code := parseRecallRequest(args, streams)
	if code != -1 {
		return code
	}
	store, err := openBank(ctx, rf.bankDir, rf.dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory recall: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	var semNote string
	if rf.withSemantic && strings.TrimSpace(req.Query) != "" {
		req.SemanticHits, semNote = runSemanticSignal(ctx, store, req.Query, req.Repo, max(rf.limit*2, 10))
	}
	res, err := store.Recall(ctx, req)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory recall: %v\n", err)
		return verb.ExitRuntime
	}
	if semNote != "" {
		res.Notes = append(res.Notes, semNote)
	}
	if rf.withGraph {
		if gh, gErr := codegraph.Lookup(ctx, paths.StateDir(), rf.root, req.Query, req.ActivePaths, rf.limit); gErr == nil {
			res.Graph = gh
		}
	}
	if rf.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatRecallText(streams.Out, res)
	return verb.ExitOK
}

func parseRecallRequest(args []string, streams verb.IO) (recallFlags, memo.RecallRequest, int) {
	var rf recallFlags
	fs := newRecallFlagSet(&rf)
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[query...]"))
	if code != -1 {
		return rf, memo.RecallRequest{}, code
	}
	cat, catOK := parseCategoryFlag(rf.category)
	if !catOK {
		fmt.Fprintf(streams.Err, "claude-code memory recall: unknown --category %q (valid: %s)\n",
			rf.category, validCategoryList())
		return rf, memo.RecallRequest{}, verb.ExitUsage
	}
	if (rf.format != "text" && rf.format != "json") || rf.limit < 0 || rf.maxBytes < 0 {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[query...]"))
		return rf, memo.RecallRequest{}, verb.ExitUsage
	}
	return rf, memo.RecallRequest{
		Query: strings.Join(pos, " "), Repo: rf.repo, Project: rf.project, Category: cat,
		ActivePaths: rf.paths, Limit: rf.limit, MaxBytes: rf.maxBytes, IncludeStale: rf.includeStale,
	}, -1
}

func runSemanticSignal(ctx context.Context, store *bank.Store, query, repo string, limit int) ([]string, string) {
	_, embedCfg, ok := dbsqlx.ProbeLocalEmbedder(ctx)
	if !ok {
		if hits, err := store.SemanticRank(ctx, query, repo, limit, 0.48); err == nil && len(hits) > 0 {
			return hits, ""
		}
		if _, err := semroute.Shared(semroute.DefaultPath(paths.StateDir())); err == nil {
			return nil, ""
		}
		return nil, "semantic recall skipped: no local embedding endpoint (Magnitude/Ollama/llama.cpp or semroute table)"
	}
	idx, err := store.Index(ctx)
	if err != nil {
		return nil, "semantic recall skipped: " + err.Error()
	}
	var docs []dbsqlx.Document
	seen := map[string]bool{}
	for _, sec := range idx.Sections {
		for _, row := range sec.Rows {
			if seen[row.Path] {
				continue
			}
			seen[row.Path] = true
			docs = append(docs, dbsqlx.Document{
				ID:      row.Path,
				Title:   row.Name,
				Content: row.Name + " — " + row.Description,
			})
		}
	}
	cfg := dbsqlx.BackendConfig{
		Provider:   dbsqlx.ProviderKind(strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_PROVIDER"))),
		Connection: strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_CONNECTION")),
		Embedding:  embedCfg,
	}
	hits, err := dbsqlx.SemanticRank(ctx, cfg, docs, query, limit)
	if err != nil {
		return nil, "semantic recall skipped: " + err.Error()
	}
	return hits, ""
}

func newRecallFlagSet(rf *recallFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("memory recall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&rf.bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&rf.dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&rf.repo, "repo", "", "filter or boost by repository name")
	fs.StringVar(&rf.project, "project", "", "filter or boost by project name")
	fs.StringVar(&rf.category, "category", "", "filter by feedback category")
	fs.StringVar(&rf.root, "root", "", "repository root for --graph lookup (default: current checkout)")
	fs.Var(&rf.paths, "path", "active file path for code-link recall (repeatable)")
	fs.IntVar(&rf.limit, "limit", 5, "maximum hits returned")
	fs.IntVar(&rf.maxBytes, "max-bytes", 0, "maximum byte budget across hits (0 = unlimited)")
	fs.BoolVar(&rf.includeStale, "include-stale", false, "include notes with stale code citations")
	fs.BoolVar(&rf.withGraph, "graph", false, "also include live read-only codegraph symbol hits")
	fs.BoolVar(&rf.withSemantic, "semantic", false, "fuse semantic similarity from local qwen/jev/Ollama embedder via dbsqlx")
	fs.StringVar(&rf.format, "format", "text", "output format (text|json)")
	return fs
}

func formatRecallText(w io.Writer, res memo.RecallResult) {
	if len(res.Hits) == 0 && len(res.Graph) == 0 {
		fmt.Fprintln(w, "none")
		formatNotes(w, res.Notes)
		return
	}
	for i, h := range res.Hits {
		line := fmt.Sprintf("%d. [%.4f] %s  %s", i+1, h.Score, h.Path, h.Name)
		fmt.Fprintln(w, textx.Truncate(line, 80))
		detail := h.Description
		if h.Snippet != "" {
			detail = h.Snippet
		}
		if detail != "" {
			fmt.Fprintf(w, "   %s\n", textx.Truncate(detail, 76))
		}
	}
	for _, g := range res.Graph {
		loc := g.File
		if g.Line > 0 {
			loc = fmt.Sprintf("%s:%d", g.File, g.Line)
		}
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("graph  %s  %s  %s", g.SymKind, g.Name, loc), 80))
	}
	formatNotes(w, res.Notes)
}

func runMemoryGraph(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory graph", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, rootFlag, format string
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&rootFlag, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "memory graph", pos, format); code != -1 {
		return code
	}
	memDir, resolvedDB := resolveBankPaths(bankDir, dbPath)
	res, err := syncRepoMap(ctx, paths.StateDir(), bank.RepoMapOptions{MemoryDir: memDir, DBPath: resolvedDB}, rootFlag)
	if err != nil {
		return verb.FailRuntime(streams, "memory graph", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	fmt.Fprintf(streams.Out, "repo: %s  note: %s  changed: %t  indexed: %t  (%d pkgs, %d files, %d symbols)\n",
		res.Repo, res.NotePath, res.Changed, res.Indexed, res.Packages, res.Files, res.Symbols)
	return verb.ExitOK
}

func runMemoryStale(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory stale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, rootFlag, format string
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&rootFlag, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code memory stale [--root <repo>] [--bank <dir>] [--db <path>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory stale: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory stale: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()

	svc := codegraph.NewService(paths.StateDir())
	stale, err := store.MarkStale(ctx, svc, paths.RepoRootOrDir(rootFlag))
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory stale: %v\n", err)
		return verb.ExitRuntime
	}
	return renderStaleLinks(streams, stale, format)
}

func renderStaleLinks(streams verb.IO, stale []memo.StaleLink, format string) int {
	if format == "json" {
		if stale == nil {
			stale = []memo.StaleLink{}
		}
		return verb.WriteJSONExit(streams, stale)
	}
	if len(stale) == 0 {
		fmt.Fprintln(streams.Out, "none")
		return verb.ExitOK
	}
	for _, s := range stale {
		loc := s.Path
		if s.Line > 0 {
			loc = fmt.Sprintf("%s:%d", s.Path, s.Line)
		}
		line := fmt.Sprintf("%s  %s  (%s)", loc, s.Ref.String(), s.Reason)
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

func runMemoryIndex(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory index", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, format string
	var writeFlag, scopesFlag, applyFlag bool
	var maxRows int
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.BoolVar(&writeFlag, "write", false, "write rendered MEMORY.md to bank directory")
	fs.BoolVar(&scopesFlag, "scopes", false, "report Global notes that name another repo (report only)")
	fs.BoolVar(&applyFlag, "apply", false, "with --scopes, record the proposed repo scopes")
	fs.IntVar(&maxRows, "max-rows", 0, "maximum pointer rows in MEMORY.md (0 = all)")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code memory index [--write] [--scopes [--apply]] [--bank <dir>] [--db <path>] "+
			"[--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory index: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	if scopesFlag {
		return execMemoryScopes(ctx, store, applyFlag, format, streams)
	}
	return execMemoryIndex(ctx, store, writeFlag, maxRows, format, streams)
}

// scopeReport is what `memory index --scopes` found: proposed repo rows, how many it wrote, notes left Global, and
// repo names in doc_scopes that have no plans folder.
type scopeReport struct {
	Repo      string               `json:"repo"`
	Proposals []bank.ScopeProposal `json:"proposals"`
	Applied   int                  `json:"applied"`
	Global    int                  `json:"global"`
	Unknown   []string             `json:"unknown_repos,omitempty"`
}

// execMemoryScopes proposes repo scopes for Global notes from the known repo names; --apply records them (D1, D3).
func execMemoryScopes(ctx context.Context, store *bank.Store, apply bool, format string, streams verb.IO) int {
	rep, err := buildScopeReport(ctx, store, apply)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	docs := map[memo.DocID]bool{}
	for _, p := range rep.Proposals {
		docs[p.Scope.DocID] = true
	}
	fmt.Fprintf(streams.Out, "scopes for %s: %d proposed for %d notes, %d applied, %d notes stay Global\n",
		rep.Repo, len(rep.Proposals), len(docs), rep.Applied, rep.Global-len(docs))
	for _, p := range rep.Proposals {
		fmt.Fprintf(streams.Out, "  %s -> %s (%q)\n", p.Scope.DocID, p.Scope.Value, p.Alias)
	}
	for _, r := range rep.Unknown {
		fmt.Fprintf(streams.Out, "  unknown repo in doc_scopes: %s (no plans folder)\n", r)
	}
	if len(rep.Proposals) > 0 && !apply {
		fmt.Fprintln(streams.Out, "record them with: claude-code memory index --scopes --apply")
	}
	return verb.ExitOK
}

func buildScopeReport(ctx context.Context, store *bank.Store, apply bool) (scopeReport, error) {
	rep := scopeReport{Repo: paths.RepoName(paths.RepoRootOrDir(""))}
	notes, err := store.Unscoped(ctx)
	if err != nil {
		return rep, err
	}
	known, err := paths.PlanRepos(paths.ConfigDir())
	if err != nil {
		return rep, fmt.Errorf("list plans folders: %w", err)
	}
	recorded, err := store.RepoValues(ctx)
	if err != nil {
		return rep, err
	}
	for _, r := range recorded {
		if !slices.Contains(known, r) {
			rep.Unknown = append(rep.Unknown, r)
		}
	}
	rep.Global, rep.Proposals = len(notes), bank.ProposeScopes(notes, append(known, rep.Unknown...), rep.Repo)
	for _, p := range rep.Proposals {
		if !apply {
			break
		}
		if err := store.SetScope(ctx, p.Scope); err != nil {
			return rep, err
		}
		rep.Applied++
	}
	return rep, nil
}

func execMemoryIndex(
	ctx context.Context,
	store *bank.Store,
	writeFlag bool,
	maxRows int,
	format string,
	streams verb.IO,
) int {
	if writeFlag {
		changed, err := store.WriteIndex(ctx, maxRows)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
			return verb.ExitRuntime
		}
		if format == "json" {
			return verb.WriteJSONExit(streams, map[string]any{"file": bank.IndexFile, "changed": changed})
		}
		if changed {
			fmt.Fprintf(streams.Out, "updated %s\n", bank.IndexFile)
		} else {
			fmt.Fprintf(streams.Out, "%s unchanged\n", bank.IndexFile)
		}
		return verb.ExitOK
	}
	idx, err := store.Index(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory index: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, idx)
	}
	verb.WriteLine(streams.Out, bank.RenderIndex(idx, maxRows))
	return verb.ExitOK
}

// bankFlags are the --bank, --db and --format flags every memory subcommand shares.
type bankFlags struct {
	bankDir, dbPath, format string
}

func newBankFlagSet(name string, bf *bankFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&bf.bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&bf.dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&bf.format, "format", "text", "output format (text|json)")
	return fs
}

const memorySearchLine = "claude-code memory search <query...> [--limit N] [--bank <dir>] [--db <path>] [--format text|json]"

// runMemorySearch is recall with a required query and no scope boosts.
func runMemorySearch(ctx context.Context, args []string, streams verb.IO) int {
	var bf bankFlags
	fs := newBankFlagSet("memory search", &bf)
	limit := fs.Int("limit", 5, "maximum hits returned")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memorySearchLine))
	if code != -1 {
		return code
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" || *limit < 0 || (bf.format != "text" && bf.format != "json") {
		verb.UsageLine(memorySearchLine)(streams.Err)
		return verb.ExitUsage
	}
	store, err := openBank(ctx, bf.bankDir, bf.dbPath)
	if err != nil {
		return verb.FailRuntime(streams, "memory search", err)
	}
	defer func() { _ = store.Close() }()
	res, err := store.Recall(ctx, memo.RecallRequest{Query: query, Limit: *limit})
	if err != nil {
		return verb.FailRuntime(streams, "memory search", err)
	}
	if bf.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	formatRecallText(streams.Out, res)
	return verb.ExitOK
}

const memoryRememberLine = "claude-code memory remember <text...|-> [--name N] [--type T] [--category C]\n" +
	"       [--into P] [--repo R] [--global] [--new] [--dry-run] [--description D] [--about kind:target]...\n" +
	"       [--bank <dir>] [--db <path>] [--format text|json]"

type rememberFlags struct {
	bankFlags
	name, kind, category, into, repo, description string
	forceNew, dryRun, global                      bool
	about                                         verb.MultiStringFlag
}

func runMemoryRemember(ctx context.Context, args []string, streams verb.IO) int {
	var rf rememberFlags
	fs := newBankFlagSet("memory remember", &rf.bankFlags)
	fs.StringVar(&rf.name, "name", "", "note name and file slug (default: from the text)")
	fs.StringVar(&rf.kind, "type", string(memo.NoteProject), "note type (user|feedback|project|reference|principle|report|topic)")
	fs.StringVar(&rf.category, "category", "", "feedback category (auto-inferred for --type feedback when omitted)")
	fs.StringVar(&rf.into, "into", "", "existing memory-relative feedback file to append into")
	fs.StringVar(&rf.repo, "repo", "", "scope the note to one repo name")
	fs.BoolVar(&rf.global, "global", false, "mark frontmatter scope: global so every repo recalls this note")
	fs.BoolVar(&rf.forceNew, "new", false, "create a new feedback file even when an existing one matches")
	fs.BoolVar(&rf.dryRun, "dry-run", false, "resolve category and target feedback file without writing")
	fs.StringVar(&rf.description, "description", "", "one-line description (default: the text's first line)")
	fs.Var(&rf.about, "about", "code citation kind:target, e.g. pkg:internal/bank (repeatable)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryRememberLine))
	if code != -1 {
		return code
	}
	cat, catOK := parseCategoryFlag(rf.category)
	if !catOK {
		fmt.Fprintf(streams.Err, "claude-code memory remember: unknown --category %q (valid: %s)\n",
			rf.category, validCategoryList())
		return verb.ExitUsage
	}
	text, err := rememberText(pos, streams.In)
	if err != nil {
		return verb.FailRuntime(streams, "memory remember", err)
	}
	note, ok := buildRememberNote(rf, cat, text)
	if !ok || (rf.format != "text" && rf.format != "json") {
		verb.UsageLine(memoryRememberLine)(streams.Err)
		return verb.ExitUsage
	}
	store, err := openBank(ctx, rf.bankDir, rf.dbPath)
	if err != nil {
		return verb.FailRuntime(streams, "memory remember", err)
	}
	defer func() { _ = store.Close() }()
	if note.Frontmatter.Type == memo.NoteFeedback || rf.into != "" {
		return execMemoryRememberFeedback(ctx, store, note, rf, streams)
	}
	return execMemoryRemember(ctx, store, note, rf.dryRun, rf.format, streams)
}

func parseCategoryFlag(raw string) (memo.FeedbackCategory, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", true
	}
	return memo.FeedbackCategory("").Parse(raw)
}

func validCategoryList() string {
	cats := memo.FeedbackCategory("").All()
	names := make([]string, len(cats))
	for i, c := range cats {
		names[i] = string(c)
	}
	return strings.Join(names, ", ")
}

// rememberText joins the positionals; a lone "-" reads the note body from stdin (capped at 1 MiB).
func rememberText(pos []string, in io.Reader) (string, error) {
	text := strings.TrimSpace(strings.Join(pos, " "))
	if text != "-" {
		return text, nil
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
	return strings.TrimSpace(string(raw)), err
}

// buildRememberNote files feedback, principles, and reports under their native folders and others under notes/.
func buildRememberNote(rf rememberFlags, cat memo.FeedbackCategory, text string) (memo.Note, bool) {
	kind := memo.NoteType(rf.kind)
	firstLine, _, _ := strings.Cut(text, "\n")
	slug := noteSlug(cmp.Or(rf.name, firstLine))
	if text == "" || slug == "" || !kind.IsValid() {
		return memo.Note{}, false
	}
	dir := "notes"
	switch kind {
	case memo.NoteFeedback:
		dir = "feedback"
	case memo.NotePrinciple:
		dir = "principles"
	case memo.NoteReport:
		dir = "reports"
	}
	scope := ""
	if rf.global {
		scope = "global"
	}
	note := memo.Note{
		Path: dir + "/" + slug + ".md",
		Frontmatter: memo.Frontmatter{
			Name: slug, Type: kind, Category: cat, Repo: strings.TrimSpace(rf.repo), Scope: scope,
			Description: textx.Truncate(cmp.Or(rf.description, firstLine), 150),
		},
		Body: text + "\n",
	}
	// An untyped ref renders verbatim; the bank's parser reads kind:target or takes a bare ref as a package.
	for _, ref := range rf.about {
		note.CodeLinks = append(note.CodeLinks, memo.LinkRef{Target: ref})
	}
	return note, true
}

func execMemoryRememberFeedback(
	ctx context.Context, store *bank.Store, note memo.Note, rf rememberFlags, streams verb.IO,
) int {
	res, err := store.RememberFeedback(ctx, note, rf.into, rf.forceNew, rf.dryRun)
	if err != nil {
		return verb.FailRuntime(streams, "memory remember", err)
	}
	if rf.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	fmt.Fprintf(streams.Out, "%s %s [category=%s]\n", res.Action, res.Path, res.Resolution.Category)
	for _, m := range res.Resolution.Matches {
		fmt.Fprintf(streams.Out, "  match %.1f  %s (%s)\n", m.Score, m.Path, m.Category)
	}
	return verb.ExitOK
}

// noteSlug keeps up to eight lowercase words of letters and digits joined by dashes.
func noteSlug(s string) string {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	return strings.Join(words[:min(len(words), 8)], "-")
}

// execMemoryRemember refuses an existing file so a remember never overwrites a note it did not write.
func execMemoryRemember(
	ctx context.Context, store *bank.Store, note memo.Note, dryRun bool, format string, streams verb.IO,
) int {
	target := filepath.Join(store.Dir(), filepath.FromSlash(note.Path))
	if _, err := os.Lstat(target); err == nil {
		return verb.FailRuntime(streams, "memory remember", fmt.Errorf("%s exists; pass another --name", note.Path))
	}
	if dryRun {
		if format == "json" {
			return verb.WriteJSONExit(streams, map[string]any{"action": "dry-run", "path": note.Path, "file": target})
		}
		fmt.Fprintln(streams.Out, textx.Truncate("dry-run "+note.Path, 80))
		return verb.ExitOK
	}
	now := time.Now().UTC()
	batch := memo.Batch{
		ID:        "remember-" + now.Format("20060102T150405.000"),
		Ops:       []memo.Op{{Kind: memo.OpUpsert, Note: &note, Reason: "memory remember"}},
		CreatedAt: now,
	}
	done, err := store.Apply(ctx, batch, 0)
	if err != nil {
		return verb.FailRuntime(streams, "memory remember", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"path": note.Path, "file": target, "batch": done})
	}
	fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("saved %s (%s)", note.Path, done.Outcome), 80))
	return verb.ExitOK
}

// memoryUpdateReport is one reindex pass plus the stale citations it leaves.
type memoryUpdateReport struct {
	Indexed      int              `json:"indexed"`
	Unchanged    int              `json:"unchanged"`
	Moved        int              `json:"moved"`
	Removed      int              `json:"removed"`
	IndexWritten bool             `json:"index_written"`
	Stale        []memo.StaleLink `json:"stale"`
}

const memoryUpdateLine = "claude-code memory update [--root <repo>] [--cwd <dir>] [--reflect [--apply] [--from-reports]]\n" +
	"       [--dream] [--trigger <name>] [--bank <dir>] [--db <path>] [--format text|json]"

func runMemoryUpdate(ctx context.Context, args []string, streams verb.IO) int {
	var bf bankFlags
	fs := newBankFlagSet("memory update", &bf)
	rootFlag := fs.String("root", "", "repository root directory")
	cwdFlag := fs.String("cwd", "", "alias for --root (LaunchAgent compatibility)")
	reflectFlag := fs.Bool("reflect", false, "preview (or --apply) captured learnings from candidates.jsonl and reports/")
	applyFlag := fs.Bool("apply", false, "with --reflect, write reflected notes/feedback and advance reflect.json")
	fromReports := fs.Bool("from-reports", true, "with --reflect, also extract findings from recent curated reports/")
	dream := fs.Bool("dream", false, "run scheduled meditate --apply consolidation pass")
	_ = fs.String("trigger", "", "trigger source label (compatibility)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryUpdateLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "memory update", pos, bf.format); code != -1 {
		return code
	}
	root := paths.RepoRootOrDir(cmp.Or(*rootFlag, *cwdFlag))
	if *dream {
		return forwardMemoryDream(ctx, bf, root, streams)
	}
	store, err := openBank(ctx, bf.bankDir, bf.dbPath)
	if err != nil {
		return verb.FailRuntime(streams, "memory update", err)
	}
	defer func() { _ = store.Close() }()
	if *reflectFlag {
		return execMemoryReflect(ctx, store, root, *applyFlag, *fromReports, bf.format, streams)
	}
	return execMemoryUpdate(ctx, store, root, bf.format, streams)
}

func forwardMemoryDream(ctx context.Context, bf bankFlags, root string, streams verb.IO) int {
	margs := []string{"--apply", "--format", bf.format}
	if root != "" {
		margs = append(margs, "--root", root)
	}
	if bf.bankDir != "" {
		margs = append(margs, "--bank", bf.bankDir)
	}
	if bf.dbPath != "" {
		margs = append(margs, "--db", bf.dbPath)
	}
	return runMemoryMeditate(ctx, margs, streams)
}

func execMemoryUpdate(ctx context.Context, store *bank.Store, root, format string, streams verb.IO) int {
	stats, err := store.Reindex(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "memory update", err)
	}
	report := memoryUpdateReport{Indexed: stats.Changed, Unchanged: max(0, stats.Scanned-stats.Changed),
		Moved: stats.Moved, Removed: stats.Removed}
	if report.IndexWritten, err = store.WriteIndex(ctx, bank.DefaultIndexRows); err != nil {
		return verb.FailRuntime(streams, "memory update", err)
	}
	svc := codegraph.NewService(paths.StateDir())
	if report.Stale, err = store.MarkStale(ctx, svc, root); err != nil {
		return verb.FailRuntime(streams, "memory update", err)
	}
	report.Stale = verb.NonNilSlice(report.Stale)
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "indexed: %d  unchanged: %d  moved: %d  removed: %d  index written: %t\n",
		report.Indexed, report.Unchanged, report.Moved, report.Removed, report.IndexWritten)
	fmt.Fprintf(streams.Out, "stale citations: %d\n", len(report.Stale))
	return renderStaleLinks(streams, report.Stale, "text")
}

func execMemoryReflect(ctx context.Context, store *bank.Store, root string, apply, fromReports bool, format string, streams verb.IO) int {
	rep, err := store.Reflect(ctx, bank.ReflectOptions{
		StateDir: paths.StateDir(), Root: root, Resolver: codegraph.NewService(paths.StateDir()),
		Apply: apply, FromReports: fromReports,
	})
	if err != nil {
		return verb.FailRuntime(streams, "memory update", err)
	}
	var buf strings.Builder
	formatReflectText(&buf, rep)
	if rep.SpillPath = spillMemoryText(ctx, root, "memory-reflect", buf.String(), 32); rep.SpillPath != "" && format != "json" {
		writeCompactSpill(streams.Out, buf.String(), rep.SpillPath, 24)
		return verb.ExitOK
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprint(streams.Out, buf.String())
	return verb.ExitOK
}

func formatReflectText(w io.Writer, r bank.ReflectReport) {
	mode := "dry-run"
	if !r.DryRun {
		mode = "applied"
	}
	fmt.Fprintf(w, "reflect (%s): candidates=%d  reports=%d  actions=%d  skipped=%d\n",
		mode, r.CandidatesRead, r.ReportsRead, len(r.Actions)-r.Skipped, r.Skipped)
	for _, a := range r.Actions {
		if a.Kind == "skip" {
			continue
		}
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  [%s] %s -> %s (%s)", a.Kind, a.Tag, a.TargetPath, a.Summary), 110))
	}
}

const memoryMeditateLine = "claude-code memory meditate [--apply] [--promote] [--dry-run] [--root <repo>] [--bank <dir>] [--db <path>]\n" +
	"       [--format text|json]"

// runMemoryMeditate audits duplicates, stale links, feedback overlaps, and nominations; --apply rotates archive.
func runMemoryMeditate(ctx context.Context, args []string, streams verb.IO) int {
	var bf bankFlags
	fs := newBankFlagSet("memory meditate", &bf)
	apply := fs.Bool("apply", false, "rotate aged handoffs (>14d) and sessionHistory.md overflow into memory/archive/")
	promote := fs.Bool("promote", false, "with --apply, materialize up to 3 principle nominations under memory/principles/")
	dryRun := fs.Bool("dry-run", false, "read the stored index without reindexing or re-marking")
	rootFlag := fs.String("root", "", "repository root directory")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryMeditateLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "memory meditate", pos, bf.format); code != -1 {
		return code
	}
	dir, _ := resolveBankPaths(bf.bankDir, bf.dbPath)
	rot, err := bank.RotateBank(dir, time.Now().UTC(), bank.RotateOptions{DryRun: !*apply || *dryRun})
	if err != nil {
		return verb.FailRuntime(streams, "memory meditate", err)
	}
	store, err := openBank(ctx, bf.bankDir, bf.dbPath)
	if err != nil {
		return verb.FailRuntime(streams, "memory meditate", err)
	}
	defer func() { _ = store.Close() }()
	root := paths.RepoRootOrDir(*rootFlag)
	report, err := store.AuditMeditate(ctx, bank.MeditateAuditOptions{
		DryRun: *dryRun, Root: root, StateDir: paths.StateDir(),
		Resolver: codegraph.NewService(paths.StateDir()), PromotePrinciples: *promote && *apply,
	})
	if err != nil {
		return verb.FailRuntime(streams, "memory meditate", err)
	}
	report.Rotation = rot
	var buf strings.Builder
	formatMeditateText(&buf, report)
	if report.SpillPath = spillMemoryText(ctx, root, "memory-meditate", buf.String(), 40); report.SpillPath != "" && bf.format != "json" {
		writeCompactSpill(streams.Out, buf.String(), report.SpillPath, 30)
		return verb.ExitOK
	}
	if bf.format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprint(streams.Out, buf.String())
	return verb.ExitOK
}

func formatMeditateText(w io.Writer, r bank.MeditateAudit) {
	if r.DryRun {
		fmt.Fprintln(w, "dry run: stored index only, nothing reindexed or re-marked")
	}
	fmt.Fprintf(w, "duplicates: %d  near-dups: %d  stale citations: %d  MEMORY.md lines: %d of %d  nominations: %d  pending-reflect: %d\n",
		len(r.Duplicates), len(r.NearDuplicates), r.StaleCount, r.IndexLines, r.IndexCap, len(r.Nominations), r.PendingCandidates)
	for _, g := range r.Duplicates {
		fmt.Fprintln(w, textx.Truncate("  dup "+g.Key, 80))
		for _, p := range g.Paths {
			fmt.Fprintln(w, textx.Truncate("      "+p, 80))
		}
	}
	for _, nd := range r.NearDuplicates {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  near-dup %.2f %s <-> %s", nd.Cosine, nd.Left, nd.Right), 100))
	}
	for _, s := range r.Stale {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  stale %s:%d  %s", s.Path, s.Line, s.Ref.String()), 80))
	}
	for _, row := range r.Overflow {
		fmt.Fprintln(w, textx.Truncate("  overflow "+row.Path, 80))
	}
	for _, u := range r.Feedback.Uncategorized {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  feedback-uncategorized %s (suggested: %s)", u.Path, u.Suggested), 80))
	}
	for _, o := range r.Feedback.Overlaps {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  feedback-overlap %.1f %s <-> %s (%s)", o.Score, o.Left, o.Right, o.Category), 80))
	}
	for _, n := range r.Nominations {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  nominate [%s] %s -> %s (%s)", n.Kind, n.Slug, n.Target, n.Reason), 100))
	}
	if rot := r.Rotation; rot.HandoffsRotated > 0 || rot.HistorySectionsRotated > 0 || len(rot.MisplacedRootNotes) > 0 {
		tag := "rotated"
		if rot.DryRun {
			tag = "rotate-candidate"
		}
		fmt.Fprintf(w, "  %s handoffs: %d (%d bytes)  history sections: %d\n",
			tag, rot.HandoffsRotated, rot.HandoffsBytes, rot.HistorySectionsRotated)
		for _, p := range rot.MisplacedRootNotes {
			fmt.Fprintln(w, textx.Truncate("  misplaced-root "+p, 80))
		}
	}
}

// spillMemoryText indexes oversized meditate/reflect reports into ctxstore so CLI output stays compact.
func spillMemoryText(ctx context.Context, root, label, text string, maxLines int) string {
	if strings.Count(text, "\n") <= maxLines {
		return ""
	}
	sctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	st, err := ctxstore.Open(sctx, ctxstore.Options{StateDir: paths.StateDir(), Workdir: root})
	if err != nil {
		return ""
	}
	defer func() { _ = st.Close() }()
	path := fmt.Sprintf("spill:%s-%d", label, time.Now().UTC().UnixMilli())
	if _, err := st.Index(sctx, memo.CtxIndexRequest{
		Worktree: root, Kind: "spill", Label: label, Path: path, Content: text,
	}); err != nil {
		return ""
	}
	return path
}

func writeCompactSpill(w io.Writer, text, spillPath string, keepLines int) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	limit := min(keepLines, len(lines))
	for _, line := range lines[:limit] {
		fmt.Fprintln(w, line)
	}
	fmt.Fprintf(w, "... (%d more lines; full output indexed at ctx_search:%s)\n", len(lines)-limit, spillPath)
}

func runMemoryMigrate(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, format string
	var files verb.MultiStringFlag
	writeIndex := true
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.Var(&files, "file", "existing index file to migrate (repeatable; default: index.md, catalog.md, MEMORY.md)")
	fs.BoolVar(&writeIndex, "write-index", true, "rewrite MEMORY.md when migration adds edges or scopes")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	store, err := openBank(ctx, bankDir, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory migrate: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Reindex(ctx); err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory migrate: %v\n", err)
		return verb.ExitRuntime
	}
	stats, err := store.MigrateIndices(ctx, bank.MigrateOptions{Files: files, WriteIndex: writeIndex})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory migrate: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, stats)
	}
	fmt.Fprintf(streams.Out, "files: %d  entries: %d  aliases: %d  edges: %d (+%d)  scopes: +%d\n",
		stats.FilesRead, stats.EntriesParsed, stats.AliasesFound, stats.EdgesTotal, stats.EdgesAdded, stats.ScopesAdded)
	return verb.ExitOK
}

type memoryInitReport struct {
	BankDir           string                 `json:"bank_dir"`
	DBPath            string                 `json:"db_path"`
	ArchiveEnv        string                 `json:"archive_env"`
	ArchiveEnvCreated bool                   `json:"archive_env_created"`
	OffDiskArchive    bool                   `json:"off_disk_archive"`
	Layout            bank.InitResult        `json:"layout"`
	Codegraph         bank.RepoMapSyncResult `json:"codegraph"`
	Reindex           bank.ReindexStats      `json:"reindex"`
	Migrate           bank.MigrateStats      `json:"migrate"`
	WroteMD           bool                   `json:"wrote_index"`
}

func runMemoryInit(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, root, format string
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&root, "root", "", "repository root for codegraph map (default: current repo)")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	rep, err := execMemoryInit(ctx, bankDir, dbPath, root)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory init: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "init %s: +%d dirs +%d files  archive_env=%s (created=%v off_disk=%v)  codegraph=%s  indexed=%d unchanged=%d removed=%d  wrote_index=%v\n",
		rep.BankDir, rep.Layout.DirsCreated, rep.Layout.FilesCreated, rep.ArchiveEnv, rep.ArchiveEnvCreated,
		rep.OffDiskArchive, rep.Codegraph.NotePath, rep.Reindex.Changed, rep.Reindex.Scanned-rep.Reindex.Changed,
		rep.Reindex.Removed, rep.WroteMD)
	return verb.ExitOK
}

func execMemoryInit(ctx context.Context, bankFlag, dbFlag, root string) (memoryInitReport, error) {
	dir, dbPath := resolveBankPaths(bankFlag, dbFlag)
	envPath := bank.DefaultArchiveEnvPath(dbPath)
	envCreated, err := bank.InitArchiveEnv(envPath)
	if err != nil {
		return memoryInitReport{}, err
	}
	archCfg, err := bank.LoadArchiveConfig(envPath, false)
	if err != nil {
		return memoryInitReport{}, err
	}
	layout, err := bank.InitLayoutWithArchive(dir, archCfg.OffDiskEnabled())
	if err != nil {
		return memoryInitReport{}, err
	}
	cgRes, err := syncRepoMap(ctx, paths.StateDir(), bank.RepoMapOptions{MemoryDir: dir, DBPath: dbPath, SkipReindex: true}, root)
	if err != nil {
		return memoryInitReport{}, err
	}
	store, err := bank.Open(ctx, dir, dbPath)
	if err != nil {
		return memoryInitReport{}, err
	}
	defer func() { _ = store.Close() }()
	reidx, err := store.Reindex(ctx)
	if err != nil {
		return memoryInitReport{}, err
	}
	mig, err := store.MigrateIndices(ctx, bank.MigrateOptions{})
	if err != nil {
		return memoryInitReport{}, err
	}
	wrote, err := store.WriteIndex(ctx, bank.DefaultIndexRows)
	if err != nil {
		return memoryInitReport{}, err
	}
	return memoryInitReport{
		BankDir: dir, DBPath: dbPath, ArchiveEnv: envPath, ArchiveEnvCreated: envCreated,
		OffDiskArchive: archCfg.OffDiskEnabled(), Layout: layout, Codegraph: cgRes,
		Reindex: reidx, Migrate: mig, WroteMD: wrote,
	}, nil
}

const memoryArchiveLine = "claude-code memory archive [--list | --restore <name>] [--dry-run] [--min-age D]\n" +
	"       [--bundle] [--keep-local] [--force] [--remote R] [--cache-remote R] [--env-file P]\n" +
	"       [--bank <dir>] [--db <path>] [--format text|json]"

func syncRepoMap(ctx context.Context, stateDir string, opts bank.RepoMapOptions, root string) (bank.RepoMapSyncResult, error) {
	m, err := codegraph.RenderRepoMap(ctx, stateDir, opts.MemoryDir, root)
	if err != nil {
		return bank.RepoMapSyncResult{}, err
	}
	changed, indexed, err := bank.WriteRepoMap(ctx, opts, m.NotePath, m.Content)
	if err != nil {
		return bank.RepoMapSyncResult{}, err
	}
	return bank.RepoMapSyncResult{
		Repo: m.Repo, Root: m.Root, NotePath: m.NotePath, Changed: changed, Indexed: indexed,
		UsedLayers: m.UsedLayers, Files: m.Files, Packages: m.Packages, Symbols: m.Symbols,
	}, nil
}
