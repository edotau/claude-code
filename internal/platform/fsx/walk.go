package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Canonical permits missing suffixes but rejects dangling symlinks rather than asserting unsafe containment.
func Canonical(path string) (string, error) {
	current, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("absolute path %q: %w", path, err)
	}
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for _, component := range slices.Backward(missing) {
				resolved = filepath.Join(resolved, component)
			}
			return resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %q: %w", path, err)
		}
		if _, statErr := os.Lstat(current); statErr == nil {
			return "", fmt.Errorf("resolve existing entry %q: %w", current, err)
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return "", fmt.Errorf("inspect %q: %w", current, statErr)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("resolve ancestor of %q: %w", path, err)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

// Within is a canonical path comparison, not a race-free authorization for subsequent filesystem operations.
func Within(root, target string) (bool, error) {
	canonicalRoot, err := Canonical(root)
	if err != nil {
		return false, err
	}
	canonicalTarget, err := Canonical(target)
	if err != nil {
		return false, err
	}
	prefix := canonicalRoot
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return canonicalTarget == canonicalRoot || strings.HasPrefix(canonicalTarget, prefix), nil
}

// Walk visits the root as "." and preserves WalkDir's lexical order without following directory symlinks.
func Walk(root string, ignore []string, fn func(rel string, d fs.DirEntry) error) error {
	for _, pattern := range ignore {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("ignore pattern %q: %w", pattern, err)
		}
	}
	return filepath.WalkDir(root, func(current string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		ignored, err := skipEntry(rel, d, ignore)
		if err != nil {
			return err
		}
		if ignored && d.IsDir() {
			return fs.SkipDir
		}
		if ignored {
			return nil
		}
		return fn(rel, d)
	})
}

func skipEntry(rel string, d fs.DirEntry, ignore []string) (bool, error) {
	if rel != "." {
		switch d.Name() {
		case ".git", "vendor", "node_modules":
			return true, nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".") {
			return true, nil
		}
	}
	return matchesIgnore(rel, ignore)
}

// Slash-free globs apply to every basename; globs with slashes are rooted at the walk root.
func matchesIgnore(rel string, ignore []string) (bool, error) {
	for _, pattern := range ignore {
		name := rel
		if !strings.Contains(pattern, "/") {
			name = path.Base(rel)
		}
		matched, err := path.Match(pattern, name)
		if err != nil {
			return false, fmt.Errorf("ignore pattern %q: %w", pattern, err)
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}
