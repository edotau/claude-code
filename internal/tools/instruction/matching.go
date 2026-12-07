package instruction

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

func validateGlob(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("instruction: empty path glob")
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("instruction glob %q: %w", pattern, err)
	}
	return nil
}

// Component-wise doublestars include zero directories, unlike filepath.Match.
func globMatch(pattern, value string) bool {
	p := strings.Split(strings.TrimPrefix(pattern, "./"), "/")
	v := strings.Split(strings.TrimPrefix(value, "./"), "/")
	memo, visited := map[[2]int]bool{}, map[[2]int]bool{}
	var match func(int, int) bool
	match = func(i, j int) bool {
		key := [2]int{i, j}
		if visited[key] {
			return memo[key]
		}
		visited[key] = true
		ok := false
		switch {
		case i == len(p):
			ok = j == len(v)
		case p[i] == "**":
			ok = match(i+1, j) || (j < len(v) && match(i, j+1))
		case j < len(v):
			hit, err := path.Match(p[i], v[j])
			ok = err == nil && hit && match(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	return match(0, 0)
}

func anyGlob(patterns []string, value string) bool {
	for _, pattern := range patterns {
		if globMatch(pattern, value) {
			return true
		}
	}
	return false
}

func commandWords(command string) ([]string, error) {
	words, err := shell.SplitWords(command)
	if err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	return words, nil
}

func (idx *Index) requestScope(req Request) ([]string, map[SectionID]bool, error) {
	paths := append([]string(nil), req.Paths...)
	triggers := map[SectionID]bool{}
	command := req.Command
	if command == "" && req.For == ForCommand {
		command = req.Text
	}
	segments, err := shell.SplitSegments(command)
	if err != nil {
		// A heredoc body or prose with an apostrophe does not lex; the first line still names the commands, and
		// failing here would drop the guidance for the whole call.
		first, _, _ := strings.Cut(command, "\n")
		if segments, err = shell.SplitSegments(first); err != nil {
			segments = nil
		}
	}
	for _, segment := range segments {
		paths = append(paths, segment.Words...)
		if err := idx.matchTriggers(segment.Words, triggers); err != nil {
			return nil, nil, err
		}
	}
	workdir := req.Workdir
	if workdir == "" {
		workdir = idx.root
	}
	for i, p := range paths {
		if filepath.IsAbs(p) {
			p, err = filepath.Rel(workdir, p)
			if err != nil {
				return nil, nil, err
			}
		}
		paths[i] = filepath.ToSlash(filepath.Clean(p))
	}
	return paths, triggers, nil
}

func (idx *Index) matchTriggers(words []string, hits map[SectionID]bool) error {
	for len(words) > 0 && strings.Contains(words[0], "=") {
		words = words[1:]
	}
	for _, trigger := range idx.manifest.Triggers {
		for _, command := range trigger.Commands {
			prefix, err := commandWords(command)
			if err != nil {
				return err
			}
			if len(words) < len(prefix) || !slices.Equal(words[:len(prefix)], prefix) {
				continue
			}
			for _, id := range trigger.Sections {
				hits[id] = true
			}
		}
	}
	return nil
}

func (idx *Index) inScope(s Section, workdir string) bool {
	if s.Scope != "harness" || workdir == "" {
		return true
	}
	rel, err := filepath.Rel(idx.root, workdir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
