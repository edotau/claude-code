package statefile

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// WriterEntry lists the state-relative path patterns one package may write.
type WriterEntry struct {
	Package  string
	Patterns []string
}

// WriterManifest is the explicit, machine-checkable map of which packages write which state paths (R42).
type WriterManifest struct {
	mu      sync.RWMutex
	entries map[string][]string
}

// NewWriterManifest returns an empty manifest.
func NewWriterManifest() *WriterManifest {
	return &WriterManifest{entries: make(map[string][]string)}
}

// Register adds patterns for pkg, ignoring empty and repeated patterns.
func (m *WriterManifest) Register(pkg string, patterns ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.entries[pkg]
	for _, p := range patterns {
		p = strings.TrimSpace(filepath.ToSlash(p))
		if p == "" || slices.Contains(current, p) {
			continue
		}
		current = append(current, p)
	}
	m.entries[pkg] = current
}

// All returns a copy of every entry sorted by package, patterns in registration order.
func (m *WriterManifest) All() []WriterEntry {
	m.mu.RLock()
	out := make([]WriterEntry, 0, len(m.entries))
	for pkg, patterns := range m.entries {
		out = append(out, WriterEntry{Package: pkg, Patterns: slices.Clone(patterns)})
	}
	m.mu.RUnlock()
	slices.SortFunc(out, func(a, b WriterEntry) int { return strings.Compare(a.Package, b.Package) })
	return out
}

// Allowed reports whether pkg is registered to write relPath; absolute and escaping paths are never allowed.
func (m *WriterManifest) Allowed(pkg, relPath string) bool {
	rel := path.Clean(filepath.ToSlash(relPath))
	if relPath == "" || path.IsAbs(rel) || filepath.IsAbs(relPath) || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, pattern := range m.entries[pkg] {
		if matchSegments(strings.Split(pattern, "/"), strings.Split(rel, "/")) {
			return true
		}
	}
	return false
}

// matchSegments applies path.Match per slash segment; "**" spans zero or more segments, bad patterns match nothing.
func matchSegments(pattern, segments []string) bool {
	for len(pattern) > 0 {
		head := pattern[0]
		if head == "**" {
			rest := pattern[1:]
			for skip := 0; skip <= len(segments); skip++ {
				if matchSegments(rest, segments[skip:]) {
					return true
				}
			}
			return false
		}
		if len(segments) == 0 {
			return false
		}
		ok, err := path.Match(head, segments[0])
		if err != nil || !ok {
			return false
		}
		pattern, segments = pattern[1:], segments[1:]
	}
	return len(segments) == 0
}
