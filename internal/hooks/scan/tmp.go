package scan

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// tmpRoots are the scratch directories the owner opened to every tool (2026-12-09); /tmp is a link on macOS.
var tmpRoots = []string{"/tmp", "/private/tmp"}

// tmpCheck allows a call that stays inside the scratch directories: a file tool by its paths, Bash by what it names.
func (s *source) tmpCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	inside := false
	switch c.kind {
	case kindRead, kindWrite:
		inside = len(c.paths) > 0 && !slices.ContainsFunc(c.paths, func(p string) bool { return !underTmp(p) })
	case kindBash:
		cmd, _ := in.ToolCommand()
		inside = bashInTmp(cmd, c.cwd)
	}
	if !inside {
		return "", ""
	}
	return event.VerdictAllow, "the call stays inside /tmp"
}

// underTmp reports a path inside a scratch directory once its symlinks are resolved, so a link out of /tmp is seen.
func underTmp(path string) bool {
	real := resolveExisting(path)
	for _, root := range tmpRoots {
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if real == root || strings.HasPrefix(real, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// resolveExisting resolves the symlinks of the longest leading part of path that exists; the rest is kept as written.
func resolveExisting(path string) string {
	path, rest := filepath.Clean(path), ""
	for {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		path, rest = parent, filepath.Join(filepath.Base(path), rest)
	}
}

// bashInTmp is deliberately narrow: every word must be provably inside /tmp, or the call is judged as any other.
func bashInTmp(cmd, cwd string) bool {
	segments, err := shell.SplitSegments(cmd)
	if err != nil || len(segments) == 0 {
		return false
	}
	inside := cwd != "" && underTmp(cwd)
	named := inside
	for _, seg := range segments {
		if seg.HasRedirect || seg.HasSubshell || seg.HasHeredoc || len(seg.Words) == 0 {
			return false // a target or a script this check cannot read
		}
		if strings.ContainsAny(seg.Words[0], "$`~=") {
			return false
		}
		for _, word := range seg.Words[1:] {
			ok, path := tmpWord(word, inside)
			if !ok {
				return false
			}
			named = named || path
		}
	}
	return named
}

// tmpWord judges one argument: ok is false when it may reach outside /tmp; path is true when it names a /tmp path.
func tmpWord(word string, inside bool) (ok, path bool) {
	if strings.ContainsAny(word, "$`") || strings.HasPrefix(word, "~") {
		return false, false
	}
	if strings.HasPrefix(word, "-") {
		_, value, has := strings.Cut(word, "=")
		if !has || value == "" {
			return true, false
		}
		word = value
	}
	if slices.Contains(strings.Split(filepath.ToSlash(word), "/"), "..") {
		return false, false
	}
	if filepath.IsAbs(word) {
		return underTmp(word), true
	}
	return inside, false // a relative word is only known to be in /tmp when the command runs there
}
