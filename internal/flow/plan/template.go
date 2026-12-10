package plan

import (
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// TemplateFile is the plan template under the config directory; Scaffold and ShapeOf read their rules from it.
const TemplateFile = "docs/templates/plan.md"

// placeholder is a template slot the author fills: an angle token of two or more characters, or the date pattern.
var placeholder = regexp.MustCompile("<[A-Za-z][^<>\n]+>|YYYY-MM-DD")

// Meta names one new plan; Scaffold writes it into the template's frontmatter, title and paths.
type Meta struct {
	Slug     string
	Title    string
	Repo     string
	Snapshot string
	Created  time.Time
}

// ID is the dated plan id, YYYY-MM-DD-<slug>, which is also the draft's file name.
func (m Meta) ID() ids.PlanID {
	return ids.PlanID(m.Created.Format(time.DateOnly) + "-" + m.Slug)
}

// ReadTemplate reads the plan template of one config directory.
func ReadTemplate(configDir string) ([]byte, error) {
	src, err := os.ReadFile(filepath.Join(configDir, filepath.FromSlash(TemplateFile)))
	if err != nil {
		return nil, fmt.Errorf("read plan template: %w", err)
	}
	return src, nil
}

// Scaffold fills the template's identity slots for one plan; every other placeholder stays for the author.
func Scaffold(template []byte, m Meta) ([]byte, error) {
	id, title := m.ID(), strings.TrimSpace(m.Title)
	if !id.IsValid() {
		return nil, fmt.Errorf("plan slug %q: want lowercase words joined by hyphens", m.Slug)
	}
	if title == "" || strings.ContainsAny(title, "\r\n") {
		return nil, errors.New("plan title: want one non-empty line")
	}
	// The dated id is listed before its parts, so one pass fills it whole and never half-replaces it.
	pairs := []string{"YYYY-MM-DD-<slug>", string(id), "YYYY-MM-DD", m.Created.Format(time.DateOnly),
		"<slug>", m.Slug, "<Title of the change>", title}
	if m.Snapshot != "" {
		pairs = append(pairs, "<git-sha>", m.Snapshot)
	}
	if m.Repo != "" {
		pairs = append(pairs, "<repo name>", m.Repo)
	}
	text := strings.NewReplacer(pairs...).Replace(unix(string(template)))
	_, body, has := textx.SplitFrontmatter(text)
	if !has {
		return nil, errors.New("plan template: no frontmatter")
	}
	head := strings.Split(text[:len(text)-len(body)], "\n")
	for i, line := range head {
		switch key, _, _ := strings.Cut(line, ":"); {
		case key == "title":
			head[i] = "title: " + yamlScalar(title)
		case key == "repo" && m.Repo != "":
			head[i] = "repo: " + yamlScalar(m.Repo)
		}
	}
	return []byte(strings.Join(head, "\n") + body), nil
}

// yamlScalar writes s as one YAML line, quoted only when plain text would change its meaning.
func yamlScalar(s string) string {
	out, err := yaml.Marshal(s)
	if line := strings.TrimSpace(string(out)); err == nil && !strings.Contains(line, "\n") {
		return line
	}
	return strconv.Quote(s)
}

// Create writes a new draft and never replaces one: created is false when path already holds a file.
func Create(path string, text []byte) (created bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(text)
	return err == nil, errors.Join(err, file.Close())
}

// Shape is what the template fixes for every plan: frontmatter keys, sections and the lines an author must replace.
type Shape struct {
	Front    []string // frontmatter keys, in template order
	Required []string // level-2 sections every plan carries
	Optional []string // level-2 sections the template marks "(when ...)"
	holders  map[string]struct{}
}

// ShapeOf reads the plan contract from the template text, so a template edit changes the check with no code change.
func ShapeOf(template []byte) (Shape, error) {
	text := unix(string(template))
	fm, _, has := textx.SplitFrontmatter(text)
	if !has {
		return Shape{}, errors.New("plan template: no frontmatter")
	}
	var front yaml.Node
	if err := yaml.Unmarshal([]byte(fm), &front); err != nil {
		return Shape{}, fmt.Errorf("plan template frontmatter: %w", err)
	}
	shape := Shape{holders: map[string]struct{}{}}
	if len(front.Content) > 0 && front.Content[0].Kind == yaml.MappingNode {
		for i := 0; i+1 < len(front.Content[0].Content); i += 2 {
			shape.Front = append(shape.Front, front.Content[0].Content[i].Value)
		}
	}
	lines := strings.Split(text, "\n")
	walk(strings.SplitSeq(text, "\n"), func(n int, line string, fenced bool) {
		trimmed := strings.TrimSpace(line)
		if name, optional, ok := section(line, fenced); ok && optional {
			shape.Optional = append(shape.Optional, name)
		} else if ok {
			shape.Required = append(shape.Required, name)
		}
		// A table header names its columns with tokens and is kept as written, so it is not a placeholder.
		header := n+1 < len(lines) && tableRule(lines[n+1])
		if placeholder.MatchString(trimmed) && !header {
			shape.holders[trimmed] = struct{}{}
		}
	})
	return shape, nil
}

// section reads a level-2 heading outside a fence; a "(when ...)" note marks the section optional.
func section(line string, fenced bool) (name string, optional, ok bool) {
	rest, found := strings.CutPrefix(line, "## ")
	if !found || fenced {
		return "", false, false
	}
	name, _, optional = strings.Cut(strings.TrimSpace(rest), " (when ")
	return name, optional, true
}

// tableRule reports the dashes row under a Markdown table header.
func tableRule(line string) bool {
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "|") && strings.Contains(line, "-") && strings.Trim(line, "|-: ") == ""
}

// walk visits every line with its 0-based number and whether a fenced block holds it; fence lines count as held.
func walk(lines iter.Seq[string], visit func(n int, line string, fenced bool)) {
	marker, n := "", 0
	for line := range lines {
		m, rest := fence(strings.TrimSpace(line))
		switch {
		case marker == "" && m != "":
			marker = m
			visit(n, line, true)
		case marker != "" && len(m) >= len(marker) && m[0] == marker[0] && rest == "":
			marker = ""
			visit(n, line, true)
		default:
			visit(n, line, marker != "")
		}
		n++
	}
}
