package instruction

import (
	"fmt"
	"os"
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

func (idx *Index) requestScope(req Request) ([]string, map[SectionID]int, error) {
	paths := append([]string(nil), req.Paths...)
	workdir := req.Workdir
	if workdir == "" {
		workdir = idx.root
	}
	triggers := map[SectionID]int{} // section -> 1-based place in its trigger's list; the first listed leads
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
		skip, err := idx.matchTriggers(segment.Words, triggers)
		if err != nil {
			return nil, nil, err
		}
		if skip < len(segment.Words) {
			paths = append(paths, existingWords(segment.Words[skip:], workdir)...)
		}
	}
	if (req.For == ForPrompt || req.For == ForBrief) && strings.Contains(req.Text, "/") {
		paths = append(paths, promptPaths(req.Text, workdir)...)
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
	slices.Sort(paths)
	return slices.Compact(paths), triggers, nil
}

// promptPaths extracts explicit slash-containing repo paths named in a prompt so path-scoped rules match directly.
func promptPaths(text, workdir string) []string {
	var words []string
	for field := range strings.FieldsSeq(text) {
		clean := strings.Trim(field, "`'\".,;:()[]{}<>")
		if strings.Contains(clean, "/") && !strings.Contains(clean, "://") {
			words = append(words, clean)
		}
	}
	return existingWords(words, workdir)
}

// existingWords keeps the words that name an existing file or directory, so flags, subcommands and typos scope nothing.
func existingWords(words []string, workdir string) []string {
	var kept []string
	for _, w := range words {
		target := strings.TrimSuffix(strings.TrimSuffix(w, "..."), "/") // a Go package pattern names its directory
		if target == "" && w != "" {
			target = "/"
		}
		if target == "" || strings.HasPrefix(target, "-") {
			continue
		}
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(workdir, resolved)
		}
		if _, err := os.Stat(resolved); err == nil {
			kept = append(kept, target)
		}
	}
	return kept
}

// matchTriggers records matching trigger sections and returns how many leading command/subcommand words to skip
// before checking remaining arguments for existing file paths.
func (idx *Index) matchTriggers(words []string, hits map[SectionID]int) (int, error) {
	lead := 0
	for lead < len(words) && strings.Contains(words[lead], "=") {
		lead++
	}
	cmdWords := words[lead:]
	if len(cmdWords) == 0 {
		return len(words), nil
	}
	skip := lead + 1 // always skip the command executable itself
	forms := commandForms(cmdWords)
	for _, trigger := range idx.manifest.Triggers {
		for _, command := range trigger.Commands {
			prefix, err := commandWords(command)
			if err != nil {
				return 0, err
			}
			if end, ok := matchFormEnd(forms, prefix); ok {
				skip = max(skip, lead+end)
				recordTriggerHits(hits, trigger.Sections)
			}
		}
	}
	return skip, nil
}

func matchFormEnd(forms []commandForm, prefix []string) (int, bool) {
	end, matched := 0, false
	for _, form := range forms {
		if len(form.words) >= len(prefix) && slices.Equal(form.words[:len(prefix)], prefix) {
			matched = true
			end = max(end, form.offset+len(prefix))
		}
	}
	return end, matched
}

func recordTriggerHits(hits map[SectionID]int, sections []SectionID) {
	for i, id := range sections {
		if hits[id] == 0 || i+1 < hits[id] {
			hits[id] = i + 1
		}
	}
}

type commandForm struct {
	words  []string
	offset int
}

// commandForms is the command as typed plus the command an `rtk` or `rtk bypass` prefix wraps, each with its tool
// named by base name: the rewrite hook runs first, so a trigger for `go test` must still see `rtk go test`.
func commandForms(words []string) []commandForm {
	if len(words) == 0 {
		return nil
	}
	named := func(w []string) []string { return append([]string{path.Base(w[0])}, w[1:]...) }
	forms := []commandForm{{words: words}, {words: named(words)}}
	if path.Base(words[0]) != "rtk" || len(words) < 2 {
		return forms
	}
	offset := 1
	inner := words[1:]
	if inner[0] == "bypass" && len(inner) > 1 {
		offset = 2
		inner = inner[1:]
	}
	return append(forms, commandForm{words: inner, offset: offset}, commandForm{words: named(inner), offset: offset})
}

func (idx *Index) inScope(s Section, workdir string) bool {
	if s.Scope != "harness" || workdir == "" {
		return true
	}
	rel, err := filepath.Rel(idx.root, workdir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
