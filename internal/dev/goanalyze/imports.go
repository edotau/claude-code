package goanalyze

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/imports"
)

// pkgFiles lists the Go files go list reports for patterns: build, test and external-test files.
type pkgFiles struct {
	Dir                                          string
	GoFiles, CgoFiles, TestGoFiles, XTestGoFiles []string
}

// goFiles resolves patterns to absolute Go file paths, the set gofmt and goimports cover.
func goFiles(patterns []string) ([]string, error) {
	args := append([]string{"list", "-json=Dir,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles"}, patterns...)
	cmd := exec.CommandContext(context.Background(), "go", args...)
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("go list: %s", msg)
		}
		return nil, fmt.Errorf("go list: %w", err)
	}
	var files []string
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p pkgFiles
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("go list output: %w", err)
		}
		for _, names := range [][]string{p.GoFiles, p.CgoFiles, p.TestGoFiles, p.XTestGoFiles} {
			for _, n := range names {
				files = append(files, filepath.Join(p.Dir, n))
			}
		}
	}
	return files, nil
}

// formatted is src as gofmt and goimports write it.
func formatted(path string, src []byte) ([]byte, error) {
	return imports.Process(path, src, nil)
}

// fixFiles rewrites every unformatted file of patterns in place, the `make format` step.
func fixFiles(patterns []string) error {
	files, err := goFiles(patterns)
	if err != nil {
		return err
	}
	gen := generated{}
	for _, p := range files {
		if gen.is(p) {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out, err := formatted(p, src)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if bytes.Equal(src, out) {
			continue
		}
		if err := os.WriteFile(p, out, 0o644); err != nil { //nolint:gosec // an existing source file keeps a normal mode
			return err
		}
	}
	return nil
}

// importFinding is the finding for p when gofmt or goimports would change it.
func importFinding(p, cwd string) (Finding, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return Finding{}, false
	}
	out, ferr := formatted(p, data)
	if ferr == nil && bytes.Equal(data, out) {
		return Finding{}, false
	}
	msg := "file is not gofmt/goimports-formatted"
	if ferr != nil {
		msg = ferr.Error()
	}
	f := Finding{Line: 1, Tool: "goimports", Message: msg, file: p, Path: filepath.ToSlash(p)}
	if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
		f.Path = filepath.ToSlash(rel)
	}
	return f, true
}

// importFindings reports each file gofmt or goimports would change, under the same exclusions as the analyzers.
func importFindings(patterns []string, cwd string) ([]Finding, error) {
	files, err := goFiles(patterns)
	if err != nil {
		return nil, err
	}
	src, gen := sources{}, generated{}
	var found []Finding
	for _, p := range files {
		if f, ok := importFinding(p, cwd); ok && !gen.is(p) && src.keep(f) {
			found = append(found, f)
		}
	}
	slices.SortFunc(found, func(a, b Finding) int { return cmp.Compare(a.Path, b.Path) })
	return found, nil
}
