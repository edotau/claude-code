package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/build"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func ReadModule(root string) (string, error) {
	mod, _, err := ReadGoMod(root)
	return mod, err
}

// ReadGoMod reads go.mod once and returns both its module path and SHA-256 hex digest.
func ReadGoMod(root string) (module, hash string, err error) {
	src, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read module: %w", err)
	}
	hash = fsx.SHA256Bytes(src)
	for line := range strings.SplitSeq(string(src), "\n") {
		fields := strings.Fields(strings.TrimPrefix(line, "\ufeff"))
		if len(fields) < 2 || fields[0] != "module" {
			continue
		}
		if strings.HasPrefix(fields[1], "\"") || strings.HasPrefix(fields[1], "`") {
			value, uerr := strconv.Unquote(fields[1])
			if uerr != nil {
				return "", hash, fmt.Errorf("module directive: %w", uerr)
			}
			return value, hash, nil
		}
		return fields[1], hash, nil
	}
	return "", hash, nil
}

func GoModHash(root string) string {
	digest, _ := fsx.SHA256File(filepath.Join(root, "go.mod"))
	return digest
}

func ListFiles(ctx context.Context, root string, ignore []string, maxFiles int) ([]string, bool, error) {
	if maxFiles <= 0 {
		maxFiles = 20000
	}
	if err := validateGlobs(ignore); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		return gitFiles(ctx, root, ignore, maxFiles)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	return walkFiles(ctx, root, ignore, maxFiles)
}

// gitFiles lists tracked and untracked files, using Lstat so a symlink never pulls in a file outside the root.
func gitFiles(ctx context.Context, root string, ignore []string, maxFiles int) ([]string, bool, error) {
	listed, err := proc.GitNUL(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, false, err
	}
	slices.Sort(listed)
	listed = slices.Compact(listed)
	var files []string
	for _, rel := range listed {
		if err := ctx.Err(); err != nil {
			return files, false, err
		}
		if ignoredPath(rel, ignore) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return files, false, fmt.Errorf("stat %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if len(files) == maxFiles {
			return files, true, nil
		}
		files = append(files, rel)
	}
	return files, false, nil
}

func walkFiles(ctx context.Context, root string, ignore []string, maxFiles int) ([]string, bool, error) {
	var files []string
	truncated := false
	err := fsx.Walk(root, nil, func(rel string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ignoredPath(rel, ignore) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if len(files) == maxFiles {
			truncated = true
			return fs.SkipAll
		}
		files = append(files, rel)
		return nil
	})
	return files, truncated, err
}

func validateGlobs(ignore []string) error {
	for _, pattern := range ignore {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("ignore pattern %q: %w", pattern, err)
		}
	}
	return nil
}

func ignoredPath(rel string, ignore []string) bool {
	end := -1
	for part := range strings.SplitSeq(rel, "/") {
		end += 1 + len(part)
		if part == ".git" || part == "vendor" || part == "node_modules" {
			return true
		}
		for _, pattern := range ignore {
			name := rel[:end]
			if !strings.Contains(pattern, "/") {
				name = part
			}
			if globPath(strings.TrimSuffix(pattern, "/"), name) {
				return true
			}
		}
	}
	return false
}

// globPath matches a slash-separated glob with ** segments; a trailing ** also matches zero segments.
func globPath(pattern, name string) bool {
	p, ps, more := strings.Cut(pattern, "/")
	n, ns, tail := strings.Cut(name, "/")
	if p == "**" {
		if !more || globPath(ps, name) {
			return true
		}
		return tail && globPath(pattern, ns)
	}
	match, _ := path.Match(p, n)
	if match && more && !tail {
		return ps == "**"
	}
	if !match || more != tail {
		return false
	}
	return !more || globPath(ps, ns)
}

func OriginForImport(imp, module string) graph.Origin {
	if module != "" && (imp == module || strings.HasPrefix(imp, module+"/")) {
		return graph.OriginLocal
	}
	first, _, _ := strings.Cut(imp, "/")
	if !strings.Contains(first, ".") {
		return graph.OriginStd
	}
	return graph.OriginExternal
}

func importDir(imp, module string) string {
	if imp == module {
		return "."
	}
	return strings.TrimPrefix(imp, module+"/")
}

func MatchBuildContext(rel string, src []byte) bool {
	match, err := matchBuildContext(rel, src)
	return err == nil && match
}

// matchBuildContext defers to go/build MatchFile for platform aliases, release tags and constraint placement.
func matchBuildContext(rel string, src []byte) (bool, error) {
	bc := build.Default
	bc.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
	return bc.MatchFile(".", path.Base(rel))
}
