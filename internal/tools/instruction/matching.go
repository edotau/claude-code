package instruction

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/paths"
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
	pattern = strings.TrimPrefix(pattern, "./")
	value = strings.TrimPrefix(value, "./")
	if !strings.ContainsAny(pattern, "*?[") {
		return value == pattern
	}
	if prefix, ok := strings.CutSuffix(pattern, "/**"); ok && !strings.ContainsAny(prefix, "*?[") {
		return value == prefix || strings.HasPrefix(value, prefix+"/")
	}
	if rest, ok := strings.CutPrefix(pattern, "**/"); ok && !strings.Contains(rest, "/") {
		hit, err := path.Match(rest, path.Base(value))
		return err == nil && hit
	}
	return globMatchSegments(strings.Split(pattern, "/"), strings.Split(value, "/"))
}

func globMatchSegments(p, v []string) bool {
	cols := len(v) + 1
	size := (len(p) + 1) * cols
	var stack [128]bool
	var dp []bool
	if size <= len(stack) {
		dp = stack[:size]
	} else {
		dp = make([]bool, size)
	}
	dp[len(p)*cols+len(v)] = true
	for i, pat := range slices.Backward(p) {
		for j := len(v); j >= 0; j-- {
			switch {
			case pat == "**":
				dp[i*cols+j] = dp[(i+1)*cols+j] || (j < len(v) && dp[i*cols+j+1])
			case j < len(v):
				hit, err := path.Match(pat, v[j])
				dp[i*cols+j] = err == nil && hit && dp[(i+1)*cols+j+1]
			}
		}
	}
	return dp[0]
}

func anyGlob(patterns []string, value string) bool {
	for _, pattern := range patterns {
		if globMatch(pattern, value) {
			return true
		}
	}
	return false
}

var cmdWordsCache sync.Map // trigger command string -> []string

func commandWords(command string) ([]string, error) {
	if cached, ok := cmdWordsCache.Load(command); ok {
		return cached.([]string), nil
	}
	words, err := shell.SplitWords(command)
	if err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	cmdWordsCache.Store(command, words)
	return words, nil
}

func (idx *Index) requestScope(req Request) ([]string, map[SectionID]int, error) {
	return ScopeRequest(idx.manifest, idx.root, req)
}

// ScopeRequest resolves normalized repo-relative paths and manifest command triggers without opening SQLite.
func ScopeRequest(m Manifest, defaultWorkdir string, req Request) ([]string, map[SectionID]int, error) {
	paths := append([]string(nil), req.Paths...)
	workdir := req.Workdir
	if workdir == "" {
		workdir = defaultWorkdir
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
		skip, err := matchTriggers(m, segment.Words, triggers)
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
func matchTriggers(m Manifest, words []string, hits map[SectionID]int) (int, error) {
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
	for _, trigger := range m.Triggers {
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

func (idx *Index) workdirInHarness(workdir string) bool {
	if workdir == "" {
		return true
	}
	if filepath.Clean(workdir) == filepath.Clean(idx.root) {
		return true
	}
	root := idx.realRoot
	if root == "" {
		root = resolveRealPath(idx.root)
	}
	dir := resolveRealPath(workdir)
	rel, err := filepath.Rel(root, dir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// Linked git worktrees outside the main checkout share the harness git common dir.
	commonWork, errW := paths.GitCommonDir(dir)
	commonRoot, errR := paths.GitCommonDir(root)
	return errW == nil && errR == nil && resolveRealPath(commonWork) == resolveRealPath(commonRoot)
}

func (idx *Index) inScope(s Section, workdir string) bool {
	if s.Scope != "harness" || workdir == "" {
		return true
	}
	return idx.workdirInHarness(workdir)
}

// resolveRealPath follows symlinks before scope checks so symlinked nested harness workdirs stay in scope.
func resolveRealPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}
