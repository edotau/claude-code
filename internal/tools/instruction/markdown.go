package instruction

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/textx"
	"go.yaml.in/yaml/v4"
)

type markdownMeta struct {
	Paths []string `yaml:"paths"`
	Scope string   `yaml:"scope"`
}

type markdownChunk struct {
	heading string
	body    string
}

func parseSections(source, raw string) ([]Section, error) {
	if !utf8.ValidString(raw) {
		return nil, fmt.Errorf("input is not UTF-8 Markdown")
	}
	fm, body, _ := textx.SplitFrontmatter(raw)
	var meta markdownMeta
	if err := yaml.Unmarshal([]byte(fm), &meta); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	if err := validatePolicy("", meta.Scope, meta.Paths); err != nil {
		return nil, err
	}
	chunks := splitMarkdown(strings.ReplaceAll(body, "\r\n", "\n"), path.Base(source))
	used := map[SectionID]bool{}
	sections := make([]Section, 0, len(chunks))
	for _, c := range chunks {
		heading := c.heading
		id := SectionID(source + "#" + heading)
		for n := 2; used[id]; n++ {
			id = SectionID(fmt.Sprintf("%s#%s [%d]", source, heading, n))
		}
		used[id] = true
		sections = append(sections, Section{ID: id, Source: SourcePath(source), Heading: heading,
			Title: heading, Body: strings.TrimSpace(c.body), Paths: meta.Paths, Scope: meta.Scope})
	}
	return sections, nil
}

// H3 content stays with its H2; fenced examples must not mint phantom sections.
func splitMarkdown(body, fallback string) []markdownChunk {
	var chunks []markdownChunk
	current := markdownChunk{heading: fallback}
	var content strings.Builder
	var fence byte
	var fenceLen int
	for _, line := range strings.SplitAfter(body, "\n") {
		trim := strings.TrimSpace(line)
		if fence != 0 {
			content.WriteString(line)
			if closesFence(trim, fence, fenceLen) {
				fence = 0
			}
			continue
		}
		if char, n := openingFence(trim); n >= 3 {
			fence, fenceLen = char, n
			content.WriteString(line)
			continue
		}
		level, title := markdownHeading(line)
		if level == 1 || level == 2 {
			if hasGuidance(content.String()) {
				current.body = content.String()
				chunks = append(chunks, current)
			}
			content.Reset()
			current = markdownChunk{heading: title}
			continue
		}
		content.WriteString(line)
	}
	if hasGuidance(content.String()) {
		current.body = content.String()
		chunks = append(chunks, current)
	}
	return chunks
}

// hasGuidance is false for whitespace and HTML comments alone: a generated-file marker above the H1 is not a section.
func hasGuidance(text string) bool {
	for {
		open := strings.Index(text, "<!--")
		if open < 0 {
			break
		}
		end := strings.Index(text[open:], "-->")
		if end < 0 {
			break
		}
		text = text[:open] + text[open+end+3:]
	}
	return strings.TrimSpace(text) != ""
}

func markdownHeading(line string) (int, string) {
	trim := strings.TrimLeft(line, " ")
	if len(line)-len(trim) > 3 {
		return 0, ""
	}
	n := len(trim) - len(strings.TrimLeft(trim, "#"))
	if n < 1 || n > 2 || len(trim) <= n || (trim[n] != ' ' && trim[n] != '\t') {
		return 0, ""
	}
	title := strings.TrimSpace(trim[n:])
	without := strings.TrimRight(title, "#")
	if len(without) < len(title) && (without == "" || strings.HasSuffix(without, " ") || strings.HasSuffix(without, "\t")) {
		title = strings.TrimSpace(without)
	}
	return n, title
}

func openingFence(line string) (byte, int) {
	if len(line) == 0 || (line[0] != '`' && line[0] != '~') {
		return 0, 0
	}
	return line[0], len(line) - len(strings.TrimLeft(line, string(line[0])))
}

func closesFence(line string, fence byte, size int) bool {
	char, n := openingFence(line)
	return char == fence && n >= size && strings.TrimSpace(line[n:]) == ""
}
