package loop

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/severity"
)

// sameIssue is a settled finding's repeat: same file and severity, nearby, and a claim about the same thing.
func sameIssue(settled, f roundFinding) bool {
	d := settled.Line - f.Line
	return settled.File == f.File && settled.Severity == f.Severity && d >= -settleWindow && d <= settleWindow &&
		claimOverlap(settled.Claim, f.Claim) >= claimOverlapMin
}

// claimOverlap is the Jaccard overlap of the two claims' lower-cased words of 4+ letters.
func claimOverlap(a, b string) float64 {
	wa, wb := claimWords(a), claimWords(b)
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	if union := len(wa) + len(wb) - inter; union > 0 {
		return float64(inter) / float64(union)
	}
	return 0
}

func claimWords(s string) map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if len([]rune(w)) >= 4 {
			words[w] = true
		}
	}
	return words
}

// wasFixedAt reports whether f lands on the lines of an earlier fixed finding (its span, else its own line).
func wasFixedAt(prev, f roundFinding) bool {
	if prev.Resolution != "fix" {
		return false
	}
	if s := prev.FixSpan; s != nil {
		return s.File == f.File && f.Line >= s.Start && f.Line <= s.End
	}
	return prev.File == f.File && prev.Line == f.Line
}

// citedFile reads rel under root after resolving symlinks (one inside the repo may point anywhere); why is the refusal.
func citedFile(root, rel string) (b []byte, why string) {
	real, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if err != nil {
		return nil, "names a file that cannot be read"
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if in, rerr := filepath.Rel(realRoot, real); err != nil || rerr != nil || !filepath.IsLocal(in) {
		return nil, "resolves outside the repo"
	}
	if b, err = os.ReadFile(real); err != nil {
		return nil, "names a file that cannot be read"
	}
	return b, ""
}

// numLines is the number of lines in b; an unterminated last line counts.
func numLines(b []byte) int {
	n := bytes.Count(b, []byte("\n"))
	if len(b) > 0 && b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// citedLine is the text of the line cite names under root, "" when it cannot be read.
func citedLine(root, cite string) string {
	relPath, line, _ := leadingCite(cite)
	rel := repoRel(root, relPath)
	if line < 1 || !filepath.IsLocal(rel) {
		return ""
	}
	b, why := citedFile(root, rel)
	if why != "" {
		return ""
	}
	lines := strings.Split(string(b), "\n")
	if line > len(lines) {
		return ""
	}
	return strings.TrimSpace(lines[line-1])
}

// citeHolds reports whether a settled contest's cite still resolves and matches its recorded line text.
func citeHolds(root string, s roundFinding) bool {
	return checkCite(root, s.Cite) == nil && (s.CiteText == "" || citedLine(root, s.Cite) == s.CiteText)
}

func checkCite(root, cite string) error {
	bad := func(why string) error {
		return fmt.Errorf("contest needs a file:line the reviewer could read: %q %s", cite, why)
	}
	relPath, line, _ := leadingCite(cite)
	if line < 1 {
		return bad("is not path:positive-line")
	}
	rel := repoRel(root, relPath)
	if !filepath.IsLocal(rel) {
		return bad("names a path outside the repo")
	}
	b, why := citedFile(root, rel)
	if why != "" {
		return bad(why)
	}
	if line > numLines(b) {
		return bad("is past the end of the file")
	}
	return nil
}

// leadingCite extracts the first path:positive-line token and optional explanatory text.
func leadingCite(s string) (path string, line int, reason string) {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] != ':' || i == 0 {
			continue
		}
		j, n := citeLine(s, i)
		if n > 0 {
			return strings.TrimSpace(s[:i]), n, strings.TrimSpace(strings.TrimLeft(s[j:], " \t\r\n;,-—"))
		}
	}
	return "", 0, ""
}

// citeLine reads the positive decimal line after a colon, stopping at an explanation delimiter.
func citeLine(s string, i int) (end, line int) {
	j := i + 1
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j == i+1 || j < len(s) && !strings.ContainsAny(s[j:j+1], " \t\r\n;,-") && !strings.HasPrefix(s[j:], "—") {
		return 0, 0
	}
	n, err := strconv.Atoi(s[i+1 : j])
	if err != nil || n < 1 {
		return 0, 0
	}
	return j, n
}

// parseSpan reads "path:start-end" with a repo-relative path and 1 <= start <= end.
func parseSpan(s string) (fixSpan, error) {
	bad := fmt.Errorf("review: --span %q is not path:start-end", s)
	i := strings.LastIndex(s, ":")
	if i < 1 || !filepath.IsLocal(s[:i]) {
		return fixSpan{}, bad
	}
	a, b, ok := strings.Cut(s[i+1:], "-")
	start, err1 := strconv.Atoi(a)
	end, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil || start < 1 || end < start {
		return fixSpan{}, bad
	}
	return fixSpan{File: filepath.ToSlash(s[:i]), Start: start, End: end}, nil
}

// reviewReportPath is where `review round --format md` writes the report: reports/ in the store, one per ledger.
func reviewReportPath(id string) string {
	return paths.MemorySub("reports", memory.DatedName("review-"+id, time.Now())+".md")
}

// findingReviewer is the reviewer part of a finding id "<reviewer>-<round>-<n>".
func findingReviewer(id string) string {
	for range 2 {
		if i := strings.LastIndex(id, "-"); i > 0 {
			id = id[:i]
		}
	}
	return id
}

// reportFindings is every finding once (its newest state), escalations first, then by severity, most severe first.
func (st *reviewFile) reportFindings() []roundFinding {
	var all []roundFinding
	for _, r := range st.Rounds {
		for _, f := range r.Findings {
			if i := slices.IndexFunc(all, func(p roundFinding) bool { return p.ID == f.ID }); i >= 0 {
				all[i] = f
			} else {
				all = append(all, f)
			}
		}
	}
	rank := func(f roundFinding) int {
		if f.Resolution == "escalate" {
			return -int(severity.Critical) - 1
		}
		return -int(severity.Of(f.Severity))
	}
	slices.SortStableFunc(all, func(a, b roundFinding) int { return cmp.Compare(rank(a), rank(b)) })
	return all
}

func reportFinding(b *strings.Builder, f roundFinding) {
	fmt.Fprintf(b, "- **%s** `%s` reviewer %s, `%s:%d`: %s\n", f.Severity, f.ID, findingReviewer(f.ID), f.File, f.Line, oneLine(f.Claim))
	how := cmp.Or(f.Resolution, "open")
	if f.Cite != "" {
		how += ", cite `" + f.Cite + "`"
	}
	if s := f.FixSpan; s != nil {
		how += fmt.Sprintf(", edit `%s:%d-%d`", s.File, s.Start, s.End)
	}
	fmt.Fprintf(b, "  - resolution: %s\n", how)
}

// markdown is the ledger's report: target, findings, rounds, settled and suppressed rows, stop reason and counts.
func (st *reviewFile) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Review %s\n\nTarget: `%s`\nDiff range: `%s..%s`\n", st.ID, cmp.Or(st.Tree, st.Repo, "unknown"), cmp.Or(st.Base, st.Head), st.Head)
	counts := map[string]int{}
	findings := st.reportFindings()
	for _, f := range findings {
		counts[cmp.Or(f.Resolution, "open")]++
	}
	reason, done := st.stop()
	state := "open"
	if counts["open"] == 0 {
		state = "resolved"
	}
	fmt.Fprintf(&b, "\nStatus: %s\nStop: %s\nCounts: fixed %d, contested %d, escalated %d, techdebt %d, open %d\n",
		state, cmp.Or(map[bool]string{true: reason}[done], "none, continue"), counts["fix"], counts["contest"], counts["escalate"], counts[resTechdebt], counts["open"])
	b.WriteString("\n## Findings\n\n")
	for _, f := range findings {
		reportFinding(&b, f)
	}
	b.WriteString("\n## Rounds\n\n")
	for _, r := range st.Rounds {
		fmt.Fprintf(&b, "- round %d, phase %s, family %s\n", r.N, cmp.Or(r.Phase, "other"), cmp.Or(r.Family, "unknown"))
		for _, v := range r.Reviewers {
			fmt.Fprintf(&b, "  - %s %s: %s\n", v.Agent, v.Model, v.Status)
		}
	}
	b.WriteString("\n## Settled\n\n")
	for _, f := range st.Settled {
		fmt.Fprintf(&b, "- `%s` `%s:%d` %s (%s)\n", f.ID, f.File, f.Line, oneLine(f.Claim), cmp.Or(f.Resolution, "settled"))
	}
	b.WriteString("\n## Suppressed\n\n")
	for _, r := range st.Rounds {
		for _, s := range r.Suppressed {
			fmt.Fprintf(&b, "- round %d %s `%s:%d` (settled %s) %s\n", r.N, s.Severity, s.File, s.Line, s.SettledID, oneLine(s.Claim))
		}
	}
	return b.String()
}

// writeReviewReport writes the Markdown report and returns its path.
func writeReviewReport(st *reviewFile) (string, error) {
	path := reviewReportPath(st.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, paths.AtomicWrite(path, []byte(memory.FormatMarkdown(st.markdown())), 0o644) // as memory fmt would
}
