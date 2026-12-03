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

// testDecl keys one top-level test function by directory, package name (p and p_test differ) and name.
type testDecl struct{ dir, pkg, name string }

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

// addedTests names the test functions base..tip adds in _test.go files; a declaration moved within its package,
// or moved unchanged to another package, does not count.
func addedTests(ctx context.Context, g *gitx.Runner, base, tip string) ([]string, error) {
	changed, err := g.DiffNames(ctx, base, tip)
	if err != nil {
		return nil, fmt.Errorf("diff %s..%s: %w", base, tip, err)
	}
	changed = slices.DeleteFunc(changed, func(p string) bool { return !strings.HasSuffix(p, "_test.go") })
	if len(changed) == 0 {
		return nil, nil
	}
	before, err := testDeclsAt(ctx, g, base, changed)
	if err != nil {
		return nil, err
	}
	after, err := testDeclsAt(ctx, g, tip, changed)
	if err != nil {
		return nil, err
	}
	removed := map[string][]string{} // name -> source of each declaration base had and tip dropped
	for d, src := range before {
		if _, ok := after[d]; !ok {
			removed[d.name] = append(removed[d.name], src)
		}
	}
	var names []string
	for d, src := range after {
		if _, ok := before[d]; ok {
			continue
		}
		if i := slices.Index(removed[d.name], src); i >= 0 { // each removal exempts one addition
			removed[d.name] = slices.Delete(removed[d.name], i, i+1)
			continue
		}
		names = append(names, path.Join(d.dir, d.name))
	}
	slices.Sort(names)
	return names, nil
}

// testDeclsAt parses the paths that exist at rev and returns each top-level test function with its source text.
func testDeclsAt(ctx context.Context, g *gitx.Runner, rev string, paths []string) (map[testDecl]string, error) {
	args := append([]string{"--literal-pathspecs", "ls-tree", "-z", "--name-only", rev, "--"}, paths...)
	out, err := g.Read(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("list test files at %s: %w", rev, err)
	}
	decls := map[testDecl]string{}
	for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if p == "" {
			continue
		}
		src, err := g.Read(ctx, "cat-file", "blob", rev+":"+p)
		if err != nil {
			return nil, fmt.Errorf("read %s at %s: %w", p, rev, err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s at %s: %w", p, rev, err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !isTestName(fn.Name.Name) {
				continue
			}
			text := string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
			decls[testDecl{dir: path.Dir(p), pkg: f.Name.Name, name: fn.Name.Name}] = text
		}
	}
	return decls, nil
}

// checkNewTests refuses a lane that adds test functions the owner has not approved (R41); --no-verify does not
// skip it, and a diff it cannot inspect holds the lane with the cause.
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
