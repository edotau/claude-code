package plans

import (
	"bufio"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/agent/wire"
)

// importerHit is one importing directory: its files and the touched import paths they use.
type importerHit struct {
	files []string
	pkgs  map[string]bool
}

// importerFileCap bounds the import-only scan (cheap: import blocks only); past it a "(partial)" entry says so.
const importerFileCap = 20000

// importerContracts lists repo dirs outside touched whose non-test Go files import a touched package (one pass).
func importerContracts(repoRoot string, touched []string, budget int) []wire.SubtreeContract {
	mod := modulePath(repoRoot)
	if mod == "" || len(touched) == 0 || budget <= 0 {
		return nil
	}
	targets := map[string]bool{}
	for _, d := range touched {
		targets[path.Join(mod, d)] = true
	}
	hits, truncated := scanImporters(repoRoot, touched, targets, budget)
	out := make([]wire.SubtreeContract, 0, len(hits))
	for _, dir := range slices.Sorted(maps.Keys(hits)) {
		h := hits[dir]
		slices.Sort(h.files)
		out = append(out, wire.SubtreeContract{
			Path:        dir,
			Summary:     "imports " + strings.Join(slices.Sorted(maps.Keys(h.pkgs)), ", "),
			KeyFiles:    h.files,
			Interface:   []string{"None"}, // the model fills these two
			SideEffects: []string{"None"},
		})
	}
	if truncated { // the scan stopped early: say the importer map is incomplete instead of looking complete
		out = append(out, partialEntry("importer scan stopped at", budget))
	}
	return out
}

// partialEntry is the subtree_index row that marks a capped scan, so a partial index never looks complete.
func partialEntry(what string, limit int) wire.SubtreeContract {
	return wire.SubtreeContract{Path: ".", Summary: "(partial) " + what + " " + strconv.Itoa(limit) + " Go files",
		Interface: []string{"None"}, SideEffects: []string{"None"}}
}

// scanImporters walks repoRoot once, recording target imports per directory; truncated: a file past budget was left.
func scanImporters(repoRoot string, touched []string, targets map[string]bool, budget int) (hits map[string]*importerHit, truncated bool) {
	hits = map[string]*importerHit{}
	fset := token.NewFileSet()
	_ = filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil // an unreadable entry is skipped, the walk goes on
		case d.IsDir() && p != repoRoot && skipImporterDir(d.Name()):
			return filepath.SkipDir
		case d.IsDir():
			return nil
		}
		rel, ok := importerFile(repoRoot, p, touched)
		if !ok {
			return nil
		}
		if budget <= 0 {
			truncated = true
			return filepath.SkipAll
		}
		budget--
		recordImports(fset, p, rel, targets, hits)
		return nil
	})
	return hits, truncated
}

func skipImporterDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules"
}

// importerFile is p's repo-relative path when it is a non-test Go file outside the touched dirs.
func importerFile(repoRoot, p string, touched []string) (string, bool) {
	if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
		return "", false
	}
	rel, err := filepath.Rel(repoRoot, p)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	return rel, !slices.Contains(touched, path.Dir(rel))
}

// recordImports parses only p's imports and files it under its directory when one is a target.
func recordImports(fset *token.FileSet, p, rel string, targets map[string]bool, hits map[string]*importerHit) {
	f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil {
		return
	}
	dir := path.Dir(rel)
	for _, im := range f.Imports {
		ip, err := strconv.Unquote(im.Path.Value)
		if err != nil || !targets[ip] {
			continue
		}
		h := hits[dir]
		if h == nil {
			h = &importerHit{pkgs: map[string]bool{}}
			hits[dir] = h
		}
		if !slices.Contains(h.files, rel) {
			h.files = append(h.files, rel)
		}
		h.pkgs[ip] = true
	}
}

// modulePath reads the module line of repoRoot/go.mod, "" when absent.
func modulePath(repoRoot string) string {
	f, err := os.Open(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "//")
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"`)
		}
	}
	_ = sc.Err() // a read error before the module line is the same as no module: no importers listed
	return ""
}
