package layers

import (
	"path"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// Assignment is the layer a package directory belongs to and its isolation unit inside that layer.
type Assignment struct {
	Layer *graph.Layer
	Unit  string
}

// normalizePath turns a pattern or target into a slash-separated, cleaned, root-relative form.
func normalizePath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "./")
	if p != "/" {
		p = strings.TrimPrefix(p, "/")
	}
	return p
}

// MatchGlob reports target matches pattern; "**" spans zero or more segments, other segments use path.Match.
func MatchGlob(pattern, target string) bool {
	pat := strings.Split(normalizePath(pattern), "/")
	tgt := strings.Split(normalizePath(target), "/")
	if len(tgt) == 1 && tgt[0] == "." {
		tgt = nil
	}
	return matchSegments(pat, tgt)
}

func matchSegments(pat, tgt []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			return matchDoubleStar(pat[1:], tgt)
		}
		if pat[0] == "." {
			pat = pat[1:]
			continue
		}
		if len(tgt) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], tgt[0])
		if err != nil || !ok {
			return false
		}
		pat, tgt = pat[1:], tgt[1:]
	}
	return len(tgt) == 0
}

// matchDoubleStar tries every split point, zero consumed segments first, so "a/**" also matches "a".
func matchDoubleStar(rest, tgt []string) bool {
	for len(rest) > 0 && rest[0] == "**" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return true
	}
	for i := 0; i <= len(tgt); i++ {
		if matchSegments(rest, tgt[i:]) {
			return true
		}
	}
	return false
}

// IsIgnored reports rel falls under one of rules.Ignore, either matched directly or below a matched directory.
func IsIgnored(rules graph.Rules, rel string) bool {
	for _, glob := range rules.Ignore {
		if MatchGlob(glob, rel) || MatchGlob(strings.TrimSuffix(normalizePath(glob), "/**")+"/**", rel) {
			return true
		}
	}
	return false
}

// Assign returns the first layer whose dirs match pkgDir; ignored and unmatched directories report false.
func Assign(rules graph.Rules, pkgDir string) (Assignment, bool) {
	dir := normalizePath(pkgDir)
	if IsIgnored(rules, dir) {
		return Assignment{}, false
	}
	for i := range rules.Layers {
		layer := &rules.Layers[i]
		for _, pattern := range layer.Dirs {
			if MatchGlob(pattern, dir) {
				return Assignment{Layer: layer, Unit: unitFor(pattern, dir)}, true
			}
		}
	}
	return Assignment{}, false
}

// unitFor is the target prefix through the first single-segment wildcard, else the pattern's static base.
func unitFor(pattern, dir string) string {
	pat := strings.Split(normalizePath(pattern), "/")
	tgt := strings.Split(dir, "/")
	for i, seg := range pat {
		if !hasWildcard(seg) {
			continue
		}
		if seg != "**" && i < len(tgt) {
			return strings.Join(tgt[:i+1], "/")
		}
		if i == 0 {
			return normalizePath(pattern)
		}
		return strings.Join(pat[:i], "/")
	}
	return normalizePath(pattern)
}

func hasWildcard(seg string) bool {
	return strings.ContainsAny(seg, "*?[")
}
