package train

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

// testPrefixes are the go test function kinds; the name rule matches cmd/go's isTest.
var testPrefixes = []string{"Test", "Benchmark", "Fuzz", "Example"}

// isTestName reports whether go test would run name: a kind prefix followed by nothing or a non-lowercase rune.
func isTestName(name string) bool {
	for _, p := range testPrefixes {
		if rest, ok := strings.CutPrefix(name, p); ok {
			r, _ := utf8.DecodeRuneInString(rest)
			return rest == "" || !unicode.IsLower(r)
		}
	}
	return false
}

// addedTests names the test functions base..tip adds; one moved or rewritten keeps its name and is not new (R41).
func addedTests(ctx context.Context, g *gitx.Runner, base, tip string) ([]string, error) {
	changed, err := g.DiffNames(ctx, base, tip)
	if err != nil {
		return nil, fmt.Errorf("diff %s..%s: %w", base, tip, err)
	}
	changed = slices.DeleteFunc(changed, func(p string) bool { return !strings.HasSuffix(p, "_test.go") })
	if len(changed) == 0 {
		return nil, nil
	}
	before, err := testNamesAt(ctx, g, base, changed)
	if err != nil {
		return nil, err
	}
	after, err := testNamesAt(ctx, g, tip, changed)
	if err != nil {
		return nil, err
	}
	var names []string
	for name, n := range after {
		if n > before[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// testNamesAt parses the paths that exist at rev and counts each top-level test function name.
func testNamesAt(ctx context.Context, g *gitx.Runner, rev string, paths []string) (map[string]int, error) {
	args := append([]string{"--literal-pathspecs", "ls-tree", "-z", "--name-only", rev, "--"}, paths...)
	out, err := g.Read(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("list test files at %s: %w", rev, err)
	}
	names := map[string]int{}
	seen := map[[3]string]bool{} // dir, package, name: build-tagged variants of one test count once
	for p := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if p == "" {
			continue
		}
		pkg, fns, err := fileTests(ctx, g, rev, p)
		if err != nil {
			return nil, err
		}
		for _, fn := range fns {
			key := [3]string{path.Dir(p), pkg, fn}
			if !seen[key] {
				seen[key] = true
				names[fn]++
			}
		}
	}
	return names, nil
}

// fileTests returns the package name and top-level test function names of p at rev.
func fileTests(ctx context.Context, g *gitx.Runner, rev, p string) (string, []string, error) {
	src, err := g.Read(ctx, "cat-file", "blob", rev+":"+p)
	if err != nil {
		return "", nil, fmt.Errorf("read %s at %s: %w", p, rev, err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), p, src, parser.SkipObjectResolution)
	if err != nil {
		return "", nil, fmt.Errorf("parse %s at %s: %w", p, rev, err)
	}
	var fns []string
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && isTestName(fn.Name.Name) {
			fns = append(fns, fn.Name.Name)
		}
	}
	return f.Name.Name, fns, nil
}

// checkNewTests refuses a lane adding unapproved test functions (R41); --no-verify and an unreadable diff do not pass.
func (t *Train) checkNewTests(ctx context.Context, it QueueItem) (bool, string) {
	if t.cfg.AllowNewTests {
		return false, ""
	}
	names, err := addedTests(ctx, t.git, it.BaseOID, it.TipOID)
	if err != nil {
		return true, "cannot check for new tests (R41): " + err.Error() +
			"; fix the cause, or with the owner's yes land with --allow-new-tests"
	}
	if len(names) == 0 {
		return false, ""
	}
	return true, "adds tests the owner has not approved (R41): " + strings.Join(names, ", ") +
		"; with the owner's yes, land with --allow-new-tests"
}
