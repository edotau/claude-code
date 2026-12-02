package instruction

import (
	"cmp"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// LinkEdge is one relative Markdown link; From and To are repo-relative slash paths.
type LinkEdge struct {
	From  string   `json:"from"`
	To    string   `json:"to"`
	Terms []string `json:"terms,omitempty"` // link text, plus the row label when the link sits in a table row
}

// mdLinkRe matches an inline link without consuming its neighbours; an image (`![alt](p)`) is skipped by offset.
var mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// mdRefDefRe matches a reference-style link definition line: `[label]: path`.
var mdRefDefRe = regexp.MustCompile(`^\s{0,3}\[([^\]]+)\]:\s*(\S+)`)

// LinkEdges lists relative links per indexed file (skips fenced code, URLs, anchors), sorted by From, To, Terms.
func LinkEdges(root string, rows []Row) []LinkEdge {
	var edges []LinkEdge
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Kind == KindVerb || r.File == "" || seen[r.File] {
			continue
		}
		seen[r.File] = true
		abs := absPath(root, r.File)
		data, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		edges = append(edges, fileEdges(root, abs, string(data))...)
	}
	slices.SortFunc(edges, func(a, b LinkEdge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), slices.Compare(a.Terms, b.Terms))
	})
	return edges
}

func fileEdges(root, abs, text string) []LinkEdge {
	var edges []LinkEdge
	from := relSlash(root, abs)
	for _, line := range proseLines(text) {
		label := ""
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "|") {
			label = firstCell(t)
		}
		for _, m := range lineLinks(line) {
			if to, ok := resolveLink(root, abs, m[1]); ok {
				edges = append(edges, LinkEdge{From: from, To: to, Terms: linkTerms(m[0], label)})
			}
		}
	}
	return edges
}

// lineLinks is each {text, destination} on line: inline links (images skipped) and reference definitions.
func lineLinks(line string) [][2]string {
	var out [][2]string
	if m := mdRefDefRe.FindStringSubmatch(line); m != nil { // `[g]: rules/guide.md` links its label to the file
		return append(out, [2]string{m[1], m[2]})
	}
	for _, ix := range mdLinkRe.FindAllStringSubmatchIndex(line, -1) {
		if ix[0] > 0 && line[ix[0]-1] == '!' {
			continue
		}
		out = append(out, [2]string{line[ix[2]:ix[3]], line[ix[4]:ix[5]]})
	}
	return out
}

// linkTerms is the link text and the table row label, trimmed and deduplicated.
func linkTerms(text, label string) []string {
	var terms []string
	for _, s := range []string{text, label} {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(terms, s) {
			terms = append(terms, s)
		}
	}
	return terms
}

// proseLines drops fenced code block lines, fences included.
func proseLines(text string) []string {
	var out []string
	fence := ""
	for line := range strings.SplitSeq(text, "\n") {
		t := strings.TrimSpace(line)
		m := fenceMark(t)
		if m != "" && fence == "" && m[0] == '`' && strings.Contains(t[len(m):], "`") {
			m = "" // an inline triple-backtick span, not a fence
		}
		switch {
		case m != "" && fence == "":
			fence = m
		case m != "" && m[0] == fence[0] && len(m) >= len(fence) && strings.Trim(t, m[:1]) == "":
			fence = ""
		case m == "" && fence == "":
			out = append(out, line)
		}
	}
	return out
}

// resolveLink returns the repo-relative target of a relative link, or false for URLs, absolute and outside paths.
func resolveLink(root, abs, link string) (string, bool) {
	link = strings.TrimSuffix(strings.TrimPrefix(link, "<"), ">") // the `<path>` destination form
	target, _, _ := strings.Cut(link, "#")
	target, _, _ = strings.Cut(target, "?") // a query string is not part of the file path
	if target == "" || strings.HasPrefix(target, "/") || strings.Contains(target, ":") {
		return "", false
	}
	target, err := url.PathUnescape(target)
	if err != nil || target == "" || strings.HasPrefix(target, "/") || strings.Contains(target, ":") {
		return "", false
	}
	rel, err := filepath.Rel(root, filepath.Join(filepath.Dir(abs), filepath.FromSlash(target)))
	if err != nil {
		return "", false
	}
	to := filepath.ToSlash(rel)
	return to, to != ".." && !strings.HasPrefix(to, "../")
}

// fenceMark returns the opening run of ``` or ~~~ on a trimmed line, else "".
func fenceMark(t string) string {
	for _, c := range []string{"`", "~"} {
		if n := len(t) - len(strings.TrimLeft(t, c)); n >= 3 {
			return t[:n]
		}
	}
	return ""
}

func firstCell(row string) string {
	cell, _, _ := strings.Cut(strings.TrimPrefix(row, "|"), "|")
	return strings.Trim(strings.TrimSpace(cell), "*`")
}

func absPath(root, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}

func relSlash(root, abs string) string {
	if r, err := filepath.Rel(root, abs); err == nil {
		return filepath.ToSlash(r)
	}
	return filepath.ToSlash(abs)
}

// Orphans lists rule, ref and skill rows no other indexed file links to, in row order.
func Orphans(root string, rows []Row) []Row {
	inbound := map[string]bool{}
	for _, e := range LinkEdges(root, rows) {
		if e.From != e.To {
			inbound[e.To] = true
		}
	}
	var out []Row
	for _, r := range rows {
		if r.Kind != KindRule && r.Kind != KindRef && r.Kind != KindSkill {
			continue
		}
		if !inbound[relSlash(root, absPath(root, r.File))] {
			out = append(out, r)
		}
	}
	return out
}
