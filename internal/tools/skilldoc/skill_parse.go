package skilldoc

import (
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/platform/textx"
)

// block is one fenced code block inside a section.
type block struct {
	lang string
	text string
	line int
}

// scanned is the Markdown pass: sections, the fenced blocks and prose of each, and the line total.
type scanned struct {
	sections []Section
	blocks   [][]block
	prose    []string
}

// Parse reads SKILL.md bytes; name is the directory name. Decode problems land in Doc.Problems.
func Parse(name string, src []byte) *Doc {
	d := &Doc{Name: name, Kind: KindProse}
	raw := string(src)
	fm, body, has := textx.SplitFrontmatter(raw)
	offset := 0
	if has {
		offset = strings.Count(raw[:len(raw)-len(body)], "\n")
		if err := yaml.Unmarshal([]byte(fm), &d.Front); err != nil {
			d.problem(1, "stage-block", LevelHigh, "frontmatter does not decode: "+firstLine(err.Error()))
		}
	}
	sc := scan(body, offset)
	d.Sections = sc.sections
	d.Lines = offset + strings.Count(body, "\n") + 1 - fencedStepLines(sc)
	d.readStages(sc)
	return d
}

// problem records a decode-time finding.
func (d *Doc) problem(line int, rule string, lv Level, msg string) {
	d.Problems = append(d.Problems, Finding{Path: d.Name, Line: line, Rule: rule, Level: lv, Msg: msg})
}

// firstLine trims a multi-line error to its first line.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// fencedStepLines counts the lines of yaml blocks under step headings, which the line cap leaves out.
func fencedStepLines(sc scanned) int {
	n := 0
	for i, s := range sc.sections {
		if _, _, ok := stepHeading(s); !ok {
			continue
		}
		for _, b := range sc.blocks[i] {
			if isYAML(b.lang) {
				n += strings.Count(b.text, "\n") + 3
			}
		}
	}
	return n
}

func isYAML(lang string) bool { return lang == "yaml" || lang == "yml" }

// scan splits Markdown into level 2-4 sections, honouring fences so a "#" in code is not a heading.
func scan(body string, offset int) scanned {
	var sc scanned
	var cur *Section
	var prose, code strings.Builder
	var blocks []block
	var open block
	fenceN := 0
	flush := func() {
		if cur == nil {
			return
		}
		cur.Body = strings.TrimSpace(cur.Body)
		sc.sections = append(sc.sections, *cur)
		sc.blocks = append(sc.blocks, blocks)
		sc.prose = append(sc.prose, strings.TrimSpace(prose.String()))
		cur, blocks = nil, nil
		prose.Reset()
	}
	for i, line := range strings.Split(body, "\n") {
		lineNo := offset + i + 1
		if fenceN > 0 {
			if n, rest := fenceOf(line); n >= fenceN && rest == "" {
				open.text, fenceN = code.String(), 0
				blocks = append(blocks, open)
				code.Reset()
			} else {
				code.WriteString(line + "\n")
			}
			addBody(cur, line)
			continue
		}
		if n, rest := fenceOf(line); n >= 3 {
			fenceN, open = n, block{lang: strings.ToLower(strings.Fields(rest + " x")[0]), line: lineNo + 1}
			addBody(cur, line)
			continue
		}
		if lv, title := headingOf(line); lv >= 2 && lv <= 4 {
			flush()
			cur = &Section{Heading: title, Level: lv, Line: lineNo}
			continue
		}
		addBody(cur, line)
		if cur != nil {
			prose.WriteString(line + "\n")
		}
	}
	flush()
	return sc
}

func addBody(s *Section, line string) {
	if s != nil {
		s.Body += line + "\n"
	}
}

// fenceOf returns the backtick run length of a fence line and the text after it; 0 when not a fence.
func fenceOf(line string) (int, string) {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 {
		return 0, ""
	}
	n := len(t) - len(strings.TrimLeft(t, "`"))
	if n < 3 {
		return 0, ""
	}
	return n, strings.TrimSpace(t[n:])
}

// headingOf returns the ATX level and text of a heading line; level 0 when the line is not one.
func headingOf(line string) (int, string) {
	n := len(line) - len(strings.TrimLeft(line, "#"))
	if n == 0 || n > 6 || len(line) <= n || line[n] != ' ' {
		return 0, ""
	}
	return n, strings.TrimSpace(strings.TrimRight(strings.TrimSpace(line[n:]), "#"))
}

// stepHeading splits "Step <ref>: <title>" and reports whether the section is a step at its level.
func stepHeading(s Section) (ref, title string, ok bool) {
	rest, found := strings.CutPrefix(s.Heading, "Step ")
	if !found || (s.Level != 3 && s.Level != 4) {
		return "", "", false
	}
	ref, title, _ = strings.Cut(rest, ":")
	return strings.TrimSpace(ref), strings.TrimSpace(title), true
}
