package goanalyze

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/imports"
)

// pkgFiles lists the Go files go list reports for patterns: build, test and external-test files.
type pkgFiles struct {
	Dir                                                          string
	GoFiles, CgoFiles, IgnoredGoFiles, TestGoFiles, XTestGoFiles []string
	ImportPath                                                   string
	Error                                                        *struct{ Err string }
}

// goFiles lists the Go files of patterns, minus excluded paths; a package that fails to load goes to broken.
func goFiles(patterns []string, cwd string) (files, broken []string, err error) {
	const fields = "-json=Dir,ImportPath,GoFiles,CgoFiles,IgnoredGoFiles,TestGoFiles,XTestGoFiles,Error"
	args := append([]string{"list", "-e", fields}, patterns...)
	cmd := exec.CommandContext(context.Background(), "go", args...)
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, nil, fmt.Errorf("go list: %s", msg)
		}
		return nil, nil, fmt.Errorf("go list: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p pkgFiles
		if err := dec.Decode(&p); err != nil {
			return nil, nil, fmt.Errorf("go list output: %w", err)
		}
		fs, bad := p.files(cwd)
		files, broken = append(files, fs...), append(broken, bad...)
	}
	return files, broken, nil
}

// files is the package's Go files outside excluded paths, or its load error when it has none.
func (p pkgFiles) files(cwd string) (files, broken []string) {
	if excludedPath(relPath(p.Dir, cwd)) {
		return nil, nil
	}
	if p.Error != nil && len(p.GoFiles)+len(p.IgnoredGoFiles)+len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 {
		return nil, []string{p.ImportPath + ": " + strings.TrimSpace(p.Error.Err)}
	}
	for _, names := range [][]string{p.GoFiles, p.CgoFiles, p.IgnoredGoFiles, p.TestGoFiles, p.XTestGoFiles} {
		for _, n := range names {
			files = append(files, filepath.Join(p.Dir, n))
		}
	}
	return files, nil
}

// relPath is p relative to cwd in slash form, or p itself when it lies outside.
func relPath(p, cwd string) string {
	if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

// excludedPath reports a path every linter skips (the path-only exclusions), such as memory/ and state/.
func excludedPath(rel string) bool {
	return slices.ContainsFunc(exclusions, func(e exclusion) bool {
		return e.path != nil && len(e.linters) == 0 && e.text == nil && e.source == nil && e.path.MatchString(rel)
	})
}

// fileArgs reports whether every pattern names a .go file; mixing files and package patterns is an error.
func fileArgs(patterns []string) (bool, error) {
	n := 0
	for _, p := range patterns {
		if strings.HasSuffix(p, ".go") {
			n++
		}
	}
	if n != 0 && n != len(patterns) {
		return false, errors.New("name .go files or package patterns, not both")
	}
	return n > 0, nil
}

// absFiles resolves file arguments against cwd, in the order given.
func absFiles(args []string, cwd string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = a
		if !filepath.IsAbs(a) {
			out[i] = filepath.Join(cwd, a)
		}
	}
	return out
}

// formatted is src as gofmt and goimports write it.
func formatted(path string, src []byte) ([]byte, error) {
	return imports.Process(path, src, nil)
}

// writeAtomic replaces p with data through a temp file in the same directory, keeping p's mode.
func writeAtomic(p string, data []byte) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".goanalyze-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := cmp.Or(werr, cerr, os.Chmod(tmp.Name(), st.Mode().Perm())); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// fixFiles rewrites every unformatted file of the patterns, or the named .go files; load failures are listed, skipped.
func fixFiles(patterns []string, cwd string, stderr io.Writer) error {
	files, err := targetFiles(patterns, cwd, stderr)
	if err != nil {
		return err
	}
	gen := generated{}
	var skipped []string
	for _, p := range files {
		if gen.is(p) {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out, err := formatted(p, src)
		if err != nil { // a file that does not parse is reported, skipped and fails the run at the end
			fmt.Fprintf(stderr, "goanalyze: skipped %s: %v\n", relPath(p, cwd), err)
			skipped = append(skipped, relPath(p, cwd))
			continue
		}
		if bytes.Equal(src, out) {
			continue
		}
		if err := writeAtomic(p, out); err != nil {
			return err
		}
	}
	if len(skipped) > 0 {
		return fmt.Errorf("skipped unparsable files: %s", strings.Join(skipped, ", "))
	}
	return nil
}

// targetFiles is the Go files to format: named .go files as given, else every file of the package patterns.
func targetFiles(patterns []string, cwd string, stderr io.Writer) ([]string, error) {
	named, err := fileArgs(patterns)
	if err != nil {
		return nil, err
	}
	if named {
		return absFiles(patterns, cwd), nil
	}
	files, broken, err := goFiles(patterns, cwd)
	for _, b := range broken {
		fmt.Fprintln(stderr, "goanalyze: skipped, does not load:", b)
	}
	return files, err
}

// importFinding is the finding for p when gofmt or goimports would change it.
func importFinding(p, cwd string) (Finding, bool, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return Finding{}, false, err
	}
	out, ferr := formatted(p, data)
	if ferr == nil && bytes.Equal(data, out) {
		return Finding{}, false, nil
	}
	msg := "file is not gofmt/goimports-formatted"
	if ferr != nil {
		msg = ferr.Error()
	}
	f := Finding{Line: 1, Tool: "goimports", Message: msg, file: p, Path: filepath.ToSlash(p)}
	if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
		f.Path = filepath.ToSlash(rel)
	}
	return f, true, nil
}

// importFindings reports each file gofmt or goimports would change, under the same exclusions as the analyzers.
func importFindings(patterns []string, cwd string, stderr io.Writer) ([]Finding, error) {
	files, err := targetFiles(patterns, cwd, stderr)
	if err != nil {
		return nil, err
	}
	src, gen := sources{}, generated{}
	var found []Finding
	for _, p := range files {
		f, ok, err := importFinding(p, cwd)
		if err != nil {
			return nil, err
		}
		if ok && !gen.is(p) && src.keep(f) {
			found = append(found, f)
		}
	}
	slices.SortFunc(found, func(a, b Finding) int { return cmp.Compare(a.Path, b.Path) })
	return found, nil
}
