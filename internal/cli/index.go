package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func cmdInstructionIndex(args []string) int {
	if code, handled := dispatchIndexSub(args); handled {
		return code
	}
	fs := helptext.NewFlagSet("index", helptext.Page{
		Usage: "claude-code index [--format text|json] [--write|--check] [--migrate]\n" +
			"       claude-code index --write --db-only [--sync]\n" +
			"       claude-code index search [flags] <query>\n" +
			"       claude-code index migrate [--dry-run] [--sync]",
		About: "Manage rules/manifest.json, rebuild guidance.db, render docs/INDEX.md and prompts, or search dense guidance."})
	format := helptext.FormatFlag(fs)
	write := fs.Bool("write", false, "rebuild guidance.db, docs/INDEX.md and generated prompts from rules/manifest.json")
	check := fs.Bool("check", false, "exit 1 when generated files or guidance.db differ from sources")
	migrate := fs.Bool("migrate", false, "apply declared migrations from rules/manifest.json before rebuilding")
	dryRun := fs.Bool("dry-run", false, "preview declared migrations without writing")
	sync := fs.Bool("sync", false, "also run agents sync after --write")
	dbOnly := fs.Bool("db-only", false, "with --write, rebuild only guidance.db without rewriting tracked files")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		return helptext.FailUsage("index: unexpected arguments (use `index search <query>` or `index migrate`)")
	}
	if *migrate || *dryRun {
		return runIndexMigrate(*dryRun, *write || !*dryRun, *sync)
	}
	if *write || *check {
		return indexOrDB(*write, *dbOnly, *sync)
	}
	return printIndexRows(*format)
}

func dispatchIndexSub(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "search":
		return cmdIndexSearch(args[1:]), true
	case "migrate":
		return cmdIndexMigrate(args[1:]), true
	}
	return 0, false
}

// indexRoot is the harness checkout enclosing cwd (a worktree gets its own), else the config dir.
func indexRoot() string {
	cfg := paths.ConfigDir()
	cwd, err := os.Getwd()
	if err != nil {
		return cfg
	}
	root, ok := instruction.HarnessRoot(cwd)
	if !ok {
		return cfg
	}
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		if realCfg, err := filepath.EvalSymlinks(cfg); err == nil && realRoot == realCfg {
			return cfg
		}
	}
	return root
}

func printIndexRows(format string) int {
	rows, err := instruction.Build(indexRoot())
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	if format == helptext.JSON {
		return helptext.WriteJSONOrFail("index", rows)
	}
	for _, row := range rows {
		fmt.Println(instruction.Line(row))
	}
	return 0
}

func init() { instruction.VerbRows = commandIndexRows }

// indexFile writes stale generated files and rebuilds guidance.db, or checks staleness when write is false.
func indexFile(write, sync bool) int {
	root := indexRoot()
	stale, err := instruction.Stale(root)
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	dbStale, err := instruction.DBStale(root)
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	if !write {
		return reportIndexStale(stale, dbStale)
	}
	if code := writeStaleFiles(root, stale); code != 0 {
		return code
	}
	return rebuildGuidanceDB(sync)
}

// indexOrDB runs the full index, or only the guidance.db rebuild for --write --db-only.
func indexOrDB(write, dbOnly, sync bool) int {
	if write && dbOnly {
		return rebuildGuidanceDB(sync)
	}
	return indexFile(write, sync)
}

// rebuildGuidanceDB rebuilds only guidance.db, never rewriting tracked files.
func rebuildGuidanceDB(sync bool) int {
	stats, err := instruction.RebuildDB(indexRoot(), false)
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	status := "current"
	if stats.Rebuilt {
		status = "rebuilt"
	}
	fmt.Printf("guidance %s %s (%d files, %d sections, %d B)\n", status, stats.Path, stats.Files, stats.Sections, stats.Bytes)
	if sync {
		return cmdAgentsSync(nil)
	}
	return 0
}

func reportIndexStale(stale []assets.SkillFile, dbStale bool) int {
	var names []string
	for _, f := range stale {
		names = append(names, f.Path)
	}
	if dbStale {
		names = append(names, "state/harness/instruction/guidance.db")
	}
	if len(names) > 0 {
		return helptext.Fail("index: stale: %s; run claude-code index --write", strings.Join(names, ", "))
	}
	return 0
}

func writeStaleFiles(root string, stale []assets.SkillFile) int {
	for _, f := range stale {
		path := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := paths.AtomicWrite(path, []byte(f.Body), 0o644); err != nil {
			return helptext.Fail("index: %v", err)
		}
		fmt.Println("wrote", path)
		if f.Path == instruction.HandbackSchemaFile {
			fmt.Println("index: the prompts embed this schema at build: rebuild claude-code, then run index --write again")
		}
	}
	return 0
}

func cmdIndexMigrate(args []string) int {
	fs := helptext.NewFlagSet("index migrate", helptext.Page{
		Usage: "claude-code index migrate [--dry-run] [--sync]",
		About: "Apply or preview declared file moves and reference rewrites from rules/manifest.json, then rebuild."})
	dryRun := fs.Bool("dry-run", false, "preview planned moves and rewrites without modifying files")
	sync := fs.Bool("sync", false, "also run agents sync after rebuilding")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		return helptext.FailUsage("index migrate: takes flags only")
	}
	return runIndexMigrate(*dryRun, !*dryRun, *sync)
}

func runIndexMigrate(dryRun, rebuild, sync bool) int {
	root := paths.ConfigDir()
	actions, err := instruction.Migrate(root, dryRun)
	if err != nil {
		return helptext.Fail("index migrate: %v", err)
	}
	if len(actions) == 0 {
		fmt.Println("index migrate: no pending migrations in rules/manifest.json")
	}
	for _, a := range actions {
		prefix := ""
		if a.DryRun {
			prefix = "[dry-run] "
		}
		printMigrationAction(prefix, a)
	}
	if dryRun || !rebuild {
		return 0
	}
	return indexFile(true, sync)
}

func printMigrationAction(prefix string, a instruction.MigrationAction) {
	switch a.Kind {
	case "move":
		fmt.Printf("%smove %s -> %s\n", prefix, a.From, a.To)
	case "conflict":
		fmt.Printf("%sconflict %s -> %s (%s)\n", prefix, a.From, a.To, a.Note)
	default:
		fmt.Printf("%srewrite %s (%d refs: %s -> %s)\n", prefix, a.File, a.Count, a.From, a.To)
	}
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	for part := range strings.SplitSeq(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

func cmdIndexSearch(args []string) int {
	fs := helptext.NewFlagSet("index search", helptext.Page{
		Usage: "claude-code index search [--path <p>] [--role <r>] [--budget N] [query]",
		About: "Query dense pre-indexed rules and skills from guidance.db."})
	format := helptext.FormatFlag(fs)
	var filePaths stringListFlag
	fs.Var(&filePaths, "path", "target file path(s) to match against rules/skills paths globs (repeatable)")
	role := fs.String("role", "", "boost sections relevant to a brief role (e.g. implementer, researcher)")
	budget := fs.Int("budget", 0, "character budget override (default from rules/manifest.json)")
	maxSec := fs.Int("max", 0, "maximum sections to return (default from rules/manifest.json)")
	includeCore := fs.Bool("all", false, "include always-loaded core sections in results")
	replay := fs.Bool("replay", false, "replay the injection log: sections injected, later used, used rate")
	orphans := fs.Bool("orphans", false, "list rules, references and skills no other indexed file links to")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	switch {
	case *replay:
		return printReplay(*format == helptext.JSON)
	case *orphans:
		return printOrphans(*format == helptext.JSON)
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" && len(filePaths) == 0 {
		return helptext.FailUsage("index search: pass a query or --path <file>")
	}
	cwd, _ := os.Getwd()
	hits, err := instruction.Search(instruction.QueryOptions{
		Root: indexRoot(), WorkDir: cwd, Query: query, Paths: filePaths,
		Role: *role, SkipCore: !*includeCore, BudgetChars: *budget, MaxSections: *maxSec,
	})
	if err != nil {
		return helptext.Fail("index search: %v", err)
	}
	if *format == helptext.JSON {
		return helptext.WriteJSONOrFail("index search", hits)
	}
	if len(hits) == 0 {
		fmt.Println("index search: no matching sections (run `claude-code index --write` if guidance.db is absent)")
		return 0
	}
	fmt.Print(strings.TrimLeft(instruction.FormatGuidance(hits), "\n"))
	return 0
}

// printReplay is `index search --replay`: the injection log's injected and later-used section counts.
func printReplay(asJSON bool) int {
	st, err := instruction.ReplayEval()
	if err != nil {
		return helptext.Fail("index search --replay: %v", err)
	}
	if asJSON {
		return helptext.WriteJSONOrFail("index search", st)
	}
	fmt.Printf("injected %d, used %d (%.1f%%), deepest used rank %d\n", st.Injected, st.Used, 100*st.UsedRate, st.MaxUsedRank)
	return 0
}

// printOrphans is `index search --orphans`: the indexed docs no other indexed file links to, one path per line.
func printOrphans(asJSON bool) int {
	root := indexRoot()
	rows, err := instruction.Build(root)
	if err != nil {
		return helptext.Fail("index search --orphans: %v", err)
	}
	files := []string{}
	seen := map[string]bool{}
	for _, r := range instruction.Orphans(root, rows) {
		p := filepath.ToSlash(r.File)
		if filepath.IsAbs(r.File) {
			if rel, err := filepath.Rel(root, r.File); err == nil {
				p = filepath.ToSlash(rel)
			}
		}
		if !seen[p] {
			seen[p] = true
			files = append(files, p)
		}
	}
	if asJSON {
		return helptext.WriteJSONOrFail("index search", files)
	}
	for _, f := range files {
		fmt.Println(f)
	}
	return 0
}

// commandIndexRows roots each entry file under root at its last internal/ or cmd/ element: no build path, no cwd.
func commandIndexRows(root string) []instruction.Row {
	var rows []instruction.Row
	for _, cmd := range commands() {
		if cmd.run == nil {
			continue
		}
		row := instruction.Row{Kind: instruction.KindVerb, Need: cmd.name + ": " + strings.Split(cmd.summary, "\n")[0]}
		if fn := runtime.FuncForPC(reflect.ValueOf(cmd.run).Pointer()); fn != nil {
			file, _ := fn.FileLine(fn.Entry())
			file = filepath.ToSlash(file)
			if i := max(strings.LastIndex(file, "/internal/"), strings.LastIndex(file, "/cmd/")); i >= 0 {
				row.File = filepath.Join(root, file[i+1:])
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func instructionIndexSpec() *helptext.Node {
	return &helptext.Node{
		Flags: []helptext.Flag{
			helptext.BoolFlag("check"), helptext.BoolFlag("db-only"), helptext.BoolFlag("dry-run"), helptext.CompletionFormatFlag(),
			helptext.BoolFlag("migrate"), helptext.BoolFlag("sync"), helptext.BoolFlag("write"),
		},
		Sub: map[string]*helptext.Node{
			"search": {Flags: []helptext.Flag{
				helptext.BoolFlag("all"), helptext.ValuedFlag("budget", nil), helptext.CompletionFormatFlag(),
				helptext.ValuedFlag("max", nil), helptext.BoolFlag("orphans"), helptext.ValuedFlag("path", nil),
				helptext.BoolFlag("replay"),
				helptext.ValuedFlag("role", nil),
			}},
			"migrate": {Flags: []helptext.Flag{helptext.BoolFlag("dry-run"), helptext.BoolFlag("sync")}},
		},
	}
}
