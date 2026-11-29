package ask

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// resTechdebt is the typed settled outcome of a finding outside the lane's changed lines: filed, never fixed.
const resTechdebt = "techdebt"

// lineSpan is an inclusive range of new-side lines.
type lineSpan struct{ start, end int }

// changedSet maps each file in a diff (new-side path) to its changed new-side lines; no spans = touched, no line info.
type changedSet map[string][]lineSpan

// parseChangedLines reads a diff's changed new-side lines and untracked files; a deletion marks both neighbours.
func parseChangedLines(diff string) changedSet {
	set, untracked, cur := changedSet{}, false, ""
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
			set[cur] = nil
		case cur != "" && strings.HasPrefix(l, "@@ "):
			start, n := hunkSide(l, "+")
			end := start + n - 1
			if n == 0 {
				end = start + 1
			}
			set[cur] = append(set[cur], lineSpan{start, end})
		}
	}
	return set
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
func techdebtLine(f roundFinding, ledger string, now time.Time) string {
	return fmt.Sprintf("- **%s:%d** (%s, %s, ledger %s %s) %s\n", f.File, f.Line, now.UTC().Format("2006-01-02"), f.Severity,
		ledger, f.ID, oneLine(f.Claim))
}

// fileTechdebt appends f to the area's techdebt note, creating it with front matter; it returns the file path.
func fileTechdebt(root string, f roundFinding, ledger string, now time.Time) (string, error) {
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
	_, werr := fh.WriteString(head + techdebtLine(f, ledger, now))
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	return path, werr
}

// settleTechdebt files open findings outside diff's changed lines and settles them, so the fixer never sees them.
func (d *reviewLoop) settleTechdebt(diff []byte) error {
	set := parseChangedLines(string(diff))
	if len(set) == 0 {
		return nil
	}
	var pre []roundFinding
	for _, f := range d.openFindings() {
		if !set.has(repoRel(d.root, f.File), f.Line) {
			pre = append(pre, f)
		}
	}
	if len(pre) == 0 {
		return nil
	}
	now := time.Now()
	for _, f := range pre {
		if _, err := fileTechdebt(d.root, f, d.st.ID, now); err != nil {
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
