package ask

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// resTechdebt is the typed settled outcome of a finding outside the lane's changed lines: filed, never fixed.
const resTechdebt = "techdebt"

// lineSpan is an inclusive range of new-side lines.
type lineSpan struct{ start, end int }

// changedSet maps each file in a diff (new-side path) to its changed new-side lines; no spans = touched, no line info.
type changedSet map[string][]lineSpan

// parseChangedLines reads added new-side lines and untracked files; deletions mark both neighbours, context never.
func parseChangedLines(diff string) changedSet {
	set, untracked, cur, next := changedSet{}, false, "", 0
	for l := range strings.Lines(diff) {
		l = strings.TrimRight(l, "\n")
		if p, ok := strings.CutPrefix(l, "new file: "); ok {
			p, _, _ = strings.Cut(p, " (")
			set[p], untracked, cur = []lineSpan{{1, math.MaxInt}}, true, p
			continue
		}
		if untracked {
			continue
		}
		switch {
		case strings.HasPrefix(l, "diff --git "):
			cur, _ = sectionPath(l)
			set[cur], next = nil, 0
		case cur != "" && strings.HasPrefix(l, "deleted file mode "):
			set[cur] = []lineSpan{{1, math.MaxInt}} // every line of a removed file is changed
		case cur != "" && strings.HasPrefix(l, "@@ "):
			next = firstNewLine(l)
		case next > 0:
			next = set.bodyLine(cur, l, next)
		}
	}
	return set
}

// firstNewLine is the new-side line a hunk body starts on; a pure deletion's header names the line before it.
func firstNewLine(header string) int {
	start, n := hunkSide(header, "+")
	if n == 0 {
		return start + 1
	}
	return start
}

// bodyLine records one hunk body line of file and returns the next new-side line number.
func (c changedSet) bodyLine(file, l string, next int) int {
	switch {
	case strings.HasPrefix(l, "+"):
		c[file] = append(c[file], lineSpan{next, next})
		return next + 1
	case strings.HasPrefix(l, "-"):
		c[file] = append(c[file], lineSpan{max(next-1, 1), next})
	case strings.HasPrefix(l, " "):
		return next + 1
	}
	return next
}

// has reports whether file:line is in the changed lines; a touched file with no line info (deleted, binary) counts.
func (c changedSet) has(file string, line int) bool {
	spans, ok := c[file]
	if !ok || len(spans) == 0 || line < 1 {
		return ok
	}
	for _, s := range spans {
		if line >= s.start && line <= s.end {
			return true
		}
	}
	return false
}

// repoRel is f as a slash path relative to root, as the diff names it.
func repoRel(root, f string) string {
	if filepath.IsAbs(f) {
		if r, err := filepath.Rel(root, f); err == nil {
			f = r
		}
	}
	return filepath.ToSlash(filepath.Clean(f))
}

var areaRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// techdebtArea is the memory/techdebt/<area>.md name for a repo-relative path.
func techdebtArea(file string) string {
	seg := strings.Split(filepath.ToSlash(file), "/")
	a := seg[0]
	if len(seg) > 2 && nestedRoots[seg[0]] {
		a = seg[1]
	}
	if a == "agent" {
		a = "agents"
	}
	if len(seg) == 1 || !areaRE.MatchString(a) {
		return "misc"
	}
	return a
}

// techdebtLine is one appended entry: severity, file:line, date, ledger finding id, then the claim.
func techdebtLine(f roundFinding, ledger, evidence string, now time.Time) string {
	l := fmt.Sprintf("- **%s:%d** (%s, %s, ledger %s %s) %s", f.File, f.Line, now.UTC().Format("2006-01-02"), f.Severity,
		ledger, f.ID, oneLine(f.Claim))
	if evidence != "" {
		l += " (reproduces on base: " + oneLine(evidence) + ")"
	}
	return l + "\n"
}

// fileTechdebt appends f to the area's techdebt note, creating it with front matter; it returns the file path.
func fileTechdebt(root string, f roundFinding, ledger, evidence string, now time.Time) (string, error) {
	area := techdebtArea(repoRel(root, f.File))
	path := paths.MemorySub("techdebt", area+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, err
	}
	var head string
	if _, err := os.Stat(path); os.IsNotExist(err) {
		head = fmt.Sprintf("---\nname: techdebt-%s\ndescription: Pre-existing findings the review loop filed instead of fixing in the lane\n"+
			"metadata:\n  node_type: memory\n  type: project\n---\n\n# Techdebt: %s\n\n", area, area)
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return path, err
	}
	_, werr := fh.WriteString(head + techdebtLine(f, ledger, evidence, now))
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	return path, werr
}

// settleTechdebt files open LOW and MEDIUM findings outside diff's changed lines; HIGH+ stay open for triage.
func (d *reviewLoop) settleTechdebt(diff []byte) error {
	set := parseChangedLines(string(diff))
	d.changed = set
	if len(set) == 0 {
		return nil
	}
	pre := d.latest(func(f roundFinding) bool {
		return f.Resolution != "" || serious(f) || set.has(repoRel(d.root, f.File), f.Line) // HIGH+ may hit an unchanged caller
	})
	if len(pre) == 0 {
		return nil
	}
	now := time.Now()
	for _, f := range pre {
		if _, err := fileTechdebt(d.root, f, d.st.ID, "", now); err != nil {
			return fmt.Errorf("techdebt not filed for %s: %w", f.ID, err)
		}
	}
	st, err := updateReview(d.st.ID, func(s *reviewFile) error {
		for _, f := range pre {
			if err := s.resolve(d.root, f.ID, resTechdebt, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		d.st = st
		loopLogf("%d finding(s) outside the changed lines filed as techdebt", len(pre))
	}
	return err
}

// baseCite checks that cite is path:line within the file as it is on base, so new code is no evidence.
func baseCite(root, base, cite string) error {
	i := strings.LastIndex(cite, ":")
	line, err := strconv.Atoi(cite[i+1:])
	switch {
	case i < 1 || err != nil || line < 1 || !filepath.IsLocal(cite[:i]):
		return fmt.Errorf("%q is not a repo-relative path:line", cite)
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	b, err := proc.RunGitRaw(ctx, root, "show", base+":"+filepath.ToSlash(cite[:i]))
	if err != nil {
		return fmt.Errorf("%q is not a file on the review base %s", cite[:i], base)
	}
	if line > numLines([]byte(b)) {
		return fmt.Errorf("%q is past the end of the file on the review base", cite)
	}
	return nil
}
