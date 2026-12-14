package bank

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

var (
	wikiRe   = regexp.MustCompile(`\[\[([^\[\]|#]+)(?:[#|][^\[\]]*)?\]\]`)
	codeRe   = regexp.MustCompile("`(pkg|file|sym):([^`\\s]+)`")
	mdLinkRe = regexp.MustCompile(`\]\(([^)\s#]+\.md)(?:#[^)]*)?\)`)
)

// pinnedKey is the Frontmatter.Extra key that carries metadata.pinned.
const pinnedKey = "pinned"

// Document kinds stored in docs.kind.
const (
	kindNote   = "note"   // names itself in frontmatter; listed in MEMORY.md and ranked by recall
	kindBank   = "bank"   // a top-level rolling file; listed, too broad to rank
	kindRecord = "record" // a report, handoff or archive; fingerprint only
)

// indexed is a parsed file plus its kind.
type indexed struct {
	memo.Note
	kind string
}

// parseNote reads one Markdown file into a Note; a file with no frontmatter is named after its stem.
func parseNote(rel string, raw []byte, info fs.FileInfo) indexed {
	text := string(raw)
	fm, body, hasFM := textx.SplitFrontmatter(text)
	n := memo.Note{ID: memo.DocID(rel), Path: rel, Body: body, Hash: fsx.SHA256Bytes(raw),
		ModTime: info.ModTime(), Size: info.Size()}
	var about []string
	if hasFM {
		n.Frontmatter, about = parseFrontmatter(fm)
	}
	kind := kindRecord
	switch {
	case n.Frontmatter.Name != "" && !retiredHandoff(rel, body):
		kind = kindNote
	case !strings.Contains(rel, "/"):
		kind = kindBank
	}
	if n.Frontmatter.Name == "" {
		n.Frontmatter.Name = strings.TrimSuffix(path.Base(rel), ".md")
	}
	if !n.Frontmatter.Type.IsValid() {
		n.Frontmatter.Type = memo.NoteTopic
	}
	if n.Frontmatter.Description == "" {
		n.Frontmatter.Description = firstHeading(body)
	}
	if kind == kindRecord {
		return indexed{Note: n, kind: kind}
	}
	n.WikiLinks, n.CodeLinks = scanLinks(rel, text, strings.Count(text, "\n")-strings.Count(body, "\n"))
	for _, ref := range about {
		if l := linkOf(rel, ref, 0); realRef(l) {
			n.CodeLinks = appendLink(n.CodeLinks, l)
		}
	}
	n.Scopes = frontmatterScopes(n)
	return indexed{Note: n, kind: kind}
}

// retiredHandoff reports a memory or plans handoff whose Status is done or superseded (schema-1 claimed reads as done).
func retiredHandoff(rel, body string) bool {
	if !isHandoffRel(rel) {
		return false
	}
	var hdr memo.HandoffHeader
	hdr.Parse(body)
	return hdr.Status == memo.HandoffDone || hdr.Status == memo.HandoffSuperseded
}

// isHandoffRel reports memory/handoffs/<file> and plans/<repo>/handoffs/<file> rel keys.
func isHandoffRel(rel string) bool {
	if strings.HasPrefix(rel, "handoffs/") {
		return true
	}
	parts := strings.Split(rel, "/")
	return len(parts) == 4 && parts[0] == "plans" && parts[2] == "handoffs"
}

// realRef drops placeholders written in prose (`file:line`, `sym:<pkg>.<Name>`): a file or package ref needs a
// slash or a dot, a symbol ref needs a dot, and none holds angle brackets or an ellipsis.
func realRef(l memo.LinkRef) bool {
	t := l.Target
	if strings.ContainsAny(t, "<>…") || strings.HasPrefix(t, ":") {
		return false
	}
	if l.Kind == memo.LinkSym {
		return strings.Contains(t, ".")
	}
	return strings.ContainsAny(t, "/.")
}

// parseFrontmatter decodes the native layout: name and description on top, the rest under metadata.
func parseFrontmatter(fm string) (memo.Frontmatter, []string) {
	var top map[string]any
	if err := yaml.Unmarshal([]byte(fm), &top); err != nil || top == nil {
		return memo.Frontmatter{}, nil
	}
	meta, _ := top["metadata"].(map[string]any)
	get := func(key string) any {
		if v, ok := meta[key]; ok {
			return v
		}
		return top[key]
	}
	f := memo.Frontmatter{Name: scalar(top["name"]), Description: scalar(top["description"]),
		Type: memo.NoteType(scalar(get("type"))), Repo: scalar(get("repo")), Project: scalar(get("project")),
		Tags: list(get("tags")), Keywords: list(get("keywords")), Scope: scalar(get("scope")), Extra: map[string]string{}}
	if cat, ok := memo.FeedbackCategory("").Parse(scalar(get("category"))); ok {
		f.Category = cat
	} else {
		for _, kw := range f.Keywords {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(kw)), "group:") {
				if cat, ok := memo.FeedbackCategory("").Parse(kw); ok {
					f.Category = cat
					break
				}
			}
		}
	}
	known := map[string]bool{"type": true, "category": true, "repo": true, "project": true, "tags": true,
		"keywords": true, "about": true, "scope": true}
	for k, v := range meta {
		if s := scalar(v); !known[k] && s != "" {
			f.Extra[k] = s
		}
	}
	return f, list(get("about"))
}

// scalar renders a YAML scalar as text; maps and lists give "".
func scalar(v any) string {
	switch t := v.(type) {
	case nil, map[string]any, []any:
		return ""
	case string:
		return strings.TrimSpace(t)
	default:
		return fmt.Sprint(t)
	}
}

// list reads a YAML list of scalars, or a single scalar as a one-item list.
func list(v any) []string {
	items, ok := v.([]any)
	if !ok {
		if s := scalar(v); s != "" {
			return []string{s}
		}
		return nil
	}
	var out []string
	for _, it := range items {
		if s := scalar(it); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// firstHeading returns the text of the first Markdown heading, the fallback description of a bank file.
func firstHeading(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "#") {
			return strings.TrimSpace(strings.TrimLeft(line, "#"))
		}
	}
	return ""
}

// scanLinks collects [[wikilinks]], relative .md links and backticked pkg:/file:/sym: refs outside code fences.
func scanLinks(rel, text string, bodyLine int) (wiki []string, code []memo.LinkRef) {
	seen := map[string]bool{}
	fenced := false
	for i, line := range strings.Split(text, "\n") {
		if i < bodyLine {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		for _, m := range wikiRe.FindAllStringSubmatch(line, -1) {
			wiki = appendOnce(wiki, seen, strings.TrimSpace(m[1]))
		}
		for _, m := range mdLinkRe.FindAllStringSubmatch(line, -1) {
			if strings.HasPrefix(m[1], "/") || strings.Contains(m[1], "://") {
				continue // a link out of the bank is not a note link
			}
			if target := path.Join(path.Dir(rel), m[1]); !strings.HasPrefix(target, "..") {
				wiki = appendOnce(wiki, seen, target)
			}
		}
		for _, m := range codeRe.FindAllStringSubmatch(line, -1) {
			if l := linkOf(rel, m[1]+":"+m[2], i+1); realRef(l) {
				code = appendLink(code, l)
			}
		}
	}
	return wiki, code
}

// linkOf builds a code link from "kind:target"; an untyped ref is taken as a package.
func linkOf(rel, ref string, line int) memo.LinkRef {
	kind, target, ok := strings.Cut(ref, ":")
	if !ok || !memo.LinkKind(kind).IsCode() {
		kind, target = string(memo.LinkPkg), ref
	}
	return memo.LinkRef{Kind: memo.LinkKind(kind), Target: target, SourceDoc: memo.DocID(rel), Line: line}
}

// appendLink adds l unless the same kind and target is already present.
func appendLink(links []memo.LinkRef, l memo.LinkRef) []memo.LinkRef {
	for _, have := range links {
		if have.Kind == l.Kind && have.Target == l.Target {
			return links
		}
	}
	return append(links, l)
}

// appendOnce adds v unless seen already holds it.
func appendOnce(items []string, seen map[string]bool, v string) []string {
	if v == "" || seen[v] {
		return items
	}
	seen[v] = true
	return append(items, v)
}

// frontmatterScopes turns the note's repo, project, category and tokenized keywords into scope rows, in a stable order.
func frontmatterScopes(n memo.Note) []memo.DocScope {
	var out []memo.DocScope
	add := func(kind memo.ScopeKind, val string) {
		if val = strings.TrimSpace(val); val != "" {
			out = append(out, memo.DocScope{DocID: n.ID, Kind: kind, Value: val, Source: "frontmatter"})
		}
	}
	add(memo.ScopeRepo, n.Frontmatter.Repo)
	add(memo.ScopeProject, n.Frontmatter.Project)
	if n.Frontmatter.Category.IsValid() {
		add(memo.ScopeCategory, string(n.Frontmatter.Category))
	}
	seen := map[string]bool{}
	var toks []string
	for _, k := range n.Frontmatter.Keywords {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(k)), "group:") {
			continue
		}
		for _, tok := range textx.Tokenize(k) {
			if len(tok) > 1 && !seen[tok] {
				seen[tok] = true
				toks = append(toks, tok)
			}
		}
	}
	sort.Strings(toks)
	for _, tok := range toks {
		add(memo.ScopeKeyword, tok)
	}
	return out
}
