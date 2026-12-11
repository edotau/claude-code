package extract

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/edotau/claude-code/internal/core/graph"
)

type MarkdownExtractor struct {
	heading *regexp.Regexp
	link    *regexp.Regexp
	span    *regexp.Regexp
}

var markdownPatterns = sync.OnceValue(func() MarkdownExtractor {
	return MarkdownExtractor{
		heading: regexp.MustCompile(`^ {0,3}#{1,6}\s+(.+?)\s*#*\s*$`),
		link:    regexp.MustCompile(`\[[^\]]*\]\(\s*<?([^\s)>]+)>?(?:\s+[^)]*)?\)`),
		span:    regexp.MustCompile("`([^`\n]+)`"),
	}
})

func NewMarkdownExtractor() *MarkdownExtractor {
	return new(markdownPatterns())
}

func (*MarkdownExtractor) Lang() graph.Lang { return graph.LangMarkdown }
func (*MarkdownExtractor) Supports(rel string) bool {
	return strings.HasSuffix(strings.ToLower(rel), ".md")
}

func (e *MarkdownExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangMarkdown, module)
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	fence := ""
	for i, line := range strings.Split(string(src), "\n") {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		if marker := fenceMarker(line); marker != "" {
			if fence == "" {
				fence = marker
			} else if strings.HasPrefix(marker, fence) {
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		if match := e.heading.FindStringSubmatch(line); match != nil {
			name := fmt.Sprintf("%s#L%d", headingSlug(match[1]), i+1)
			addSymbol(&f, name, "", graph.SymHeading, i+1, i+1)
			f.Symbols[len(f.Symbols)-1].Name = match[1]
		}
		for _, pattern := range []*regexp.Regexp{e.link, e.span} {
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				addMarkdownReference(&f, root, match[1], i+1)
			}
		}
	}
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func fenceMarker(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
		return strings.TrimRightFunc(line, func(r rune) bool { return r != rune(line[0]) })
	}
	return ""
}

func headingSlug(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "heading"
	}
	return b.String()
}

func addMarkdownReference(f *FileFacts, root, target string, line int) {
	id := markdownTarget(root, f.File.Path, target)
	if id != "" {
		f.Edges = append(f.Edges, factEdge(f, f.File.ID, id, graph.EdgeReferences, line))
	}
}

func markdownTarget(root, rel, raw string) graph.NodeID {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "sym:") {
		return graph.NodeID(raw)
	}
	raw, forced := markdownPath(raw)
	if raw == "" {
		return ""
	}
	resolved := referencePath(root, rel, raw)
	if forced != "" {
		resolved = cleanRelative(raw)
	}
	if resolved == "" {
		return ""
	}
	if forced != "" {
		return graph.NodeID(forced + resolved)
	}
	if symbol := pathSymbol(root, resolved); symbol != "" {
		return graph.NodeID("sym:" + symbol)
	}
	return pathTarget(root, resolved)
}

func markdownPath(raw string) (string, string) {
	forced := ""
	for _, prefix := range []string{"file:", "pkg:"} {
		if value, ok := strings.CutPrefix(raw, prefix); ok {
			forced, raw = prefix, value
			break
		}
	}
	if strings.ContainsAny(raw, " \t\n:") || strings.HasPrefix(raw, "//") {
		return "", ""
	}
	raw, _, _ = strings.Cut(raw, "#")
	raw, _, _ = strings.Cut(raw, "?")
	raw, _ = url.PathUnescape(raw)
	if !strings.Contains(raw, "/") && path.Ext(raw) == "" && forced == "" {
		return "", ""
	}
	return raw, forced
}

func referencePath(root, rel, target string) string {
	if value, ok := strings.CutPrefix(target, "/"); ok {
		return cleanRelative(value)
	}
	local := cleanRelative(path.Join(path.Dir(rel), target))
	if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
		return local
	}
	rooted := cleanRelative(target)
	if root != "" && pathExists(root, rooted) {
		return rooted
	}
	if root != "" && pathExists(root, local) {
		return local
	}
	first, _, _ := strings.Cut(target, "/")
	switch first {
	case "internal", "cmd", "rules", "skills", "agents", "commands", "mods", "docs", "plans":
		return rooted
	}
	return local
}

func cleanRelative(rel string) string {
	rel = path.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return ""
	}
	return rel
}

func pathExists(root, rel string) bool {
	if rel == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func pathTarget(root, rel string) graph.NodeID {
	if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); root != "" && err == nil {
		if info.IsDir() {
			return graph.NodeID("pkg:" + rel)
		}
		return graph.NodeID("file:" + rel)
	}
	if path.Ext(rel) == "" {
		return graph.NodeID("pkg:" + rel)
	}
	return graph.NodeID("file:" + rel)
}

func pathSymbol(root, rel string) string {
	base, member, ok := strings.Cut(path.Base(rel), ".")
	if !ok || member == "" || !unicode.IsUpper([]rune(member)[0]) {
		return ""
	}
	dir := path.Join(path.Dir(rel), base)
	if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir))); root != "" && err == nil && info.IsDir() {
		return dir + "." + member
	}
	return ""
}
