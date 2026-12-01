package planlint

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

var (
	placeholderRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\bTBD\b|\bTODO\b|<[^<>\s/][^<>]*>`) })
	markupRe      = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)^<(?:!--|https?:|ftp:|mailto:|(?:a|b|br|code|details|div|em|hr|i|img|kbd|li|ol|p|pre|span|strong|sub|summary|sup|table|tbody|td|th|thead|tr|ul)(?:\s+[^<>]*)?/?>|[^<>\s@]+@[^<>\s@]+>)`)
	})
	codeSpanRe  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("``[^`]+``|`[^`]*`") })
	taskStartRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^\s*- \[[ xX]\]\s+(Phase\s+\d+\.(?:\d+|[vV]))\b`)
	})
	phaseHeadRe    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^###\s+Phase\s+\d+`) })
	shapeHeadingRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^#{1,3}\s`) })
	ownsAttrRe     = sync.OnceValue(func() *regexp.Regexp { return attrRe("owns") })
	leafAttrRe     = sync.OnceValue(func() *regexp.Regexp { return attrRe("leaf") })
	liveCheckRe    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)\blive[\s-]+check\b`) })
)

// attrRe matches key: and captures its value up to the next attribute key.
func attrRe(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b` + key + `:(.*?)(?:\s+[—–]\s|\s+[a-z][a-z-]*:(?:\s|$)|$)`)
}

// hasAttr reports whether task holds an attribute whose value has more than separators.
func hasAttr(re *regexp.Regexp, task string) bool {
	for _, m := range re.FindAllStringSubmatch(task, -1) {
		if strings.Trim(m[1], " \t—–-`*,") != "" {
			return true
		}
	}
	return false
}

// shapeFindings is the advisory plan-shape self-check; its rows never move the verdict.
func shapeFindings(text string) []finding {
	var out []finding
	add := func(line int, cat, matched, msg string) {
		out = append(out, finding{Line: line, Category: cat, Matched: matched, Message: msg, Context: textutil.TruncateRunes(matched, 120)})
	}
	lines := splitLines(text)
	mask := fenceMask(lines)
	for i, l := range lines {
		if mask[i] {
			continue
		}
		for _, m := range placeholderRe().FindAllString(codeSpanRe().ReplaceAllString(l, ""), -1) {
			if strings.HasPrefix(m, "<") && markupRe().MatchString(m) {
				continue
			}
			add(i+1, "placeholder", m, "Placeholder text. Replace it with the real content.")
			break
		}
	}
	shapeTasks(lines, mask, add)
	shapePhases(lines, mask, add)
	return out
}

// mdFence tracks an open code fence: its delimiter byte and opening length.
type mdFence struct {
	char byte
	n    int
}

// fenceRun returns the trimmed line and the length of its leading ` or ~ run (0 when under 3).
func fenceRun(line string) (string, int) {
	t := strings.TrimSpace(line)
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return t, 0
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	return t, n * min(1, n/3)
}

// step feeds one line and reports whether it is a fence delimiter; a close matches char, length and has no info.
func (f *mdFence) step(line string) bool {
	t, n := fenceRun(line)
	if n == 0 {
		return false
	}
	if f.n == 0 {
		if t[0] == '`' && strings.Contains(t[n:], "`") {
			return false
		}
		f.char, f.n = t[0], n
		return true
	}
	if t[0] == f.char && n >= f.n && strings.TrimSpace(t[n:]) == "" {
		f.n = 0
		return true
	}
	return false
}

// fenceMask marks every line inside a fenced block, delimiters included.
func fenceMask(lines []string) []bool {
	mask := make([]bool, len(lines))
	var f mdFence
	for i, l := range lines {
		d := f.step(l)
		mask[i] = d || f.n > 0
	}
	return mask
}

// isShellInfo reports whether a fence info string names a shell; untagged fences are samples, not gates.
func isShellInfo(line string) bool {
	info := strings.Fields(strings.TrimLeft(strings.TrimSpace(line), "`~"))
	return len(info) > 0 && slices.Contains([]string{"sh", "bash", "shell", "console", "zsh", "make"}, strings.ToLower(info[0]))
}

// hasGateBlock reports whether the phase's first closed shell fence holds a command line (not blank or a comment).
func hasGateBlock(body []string) bool {
	var f mdFence
	content, shell := false, false
	for _, l := range body {
		was := f.n > 0
		if f.step(l) {
			if was && shell {
				return content // the first shell fence is the gate (docs/templates/plan.md): judge only it
			}
			content, shell = false, !was && isShellInfo(l)
			continue
		}
		if t := strings.TrimSpace(l); shell && t != "" && !strings.HasPrefix(t, "#") {
			content = true
		}
	}
	return false
}

// taskText joins a task line with its indented continuation lines, stopping at a blank line or the next item.
func taskText(first string, rest []string) string {
	var task strings.Builder
	task.WriteString(first)
	for _, c := range rest {
		if strings.TrimSpace(c) == "" || (c[0] != ' ' && c[0] != '\t') || strings.HasPrefix(strings.TrimSpace(c), "- ") {
			break
		}
		task.WriteByte(' ')
		task.WriteString(c)
	}
	return task.String()
}

// shapeTasks flags each non-manual task whose joined text lacks an owns: or leaf: attribute.
func shapeTasks(lines []string, mask []bool, add func(int, string, string, string)) {
	for i, l := range lines {
		if mask[i] {
			continue
		}
		m := taskStartRe().FindStringSubmatch(l)
		if m == nil || strings.HasSuffix(strings.ToUpper(m[1]), ".V") {
			continue
		}
		task := taskText(l, lines[i+1:])
		if !hasAttr(ownsAttrRe(), task) {
			add(i+1, "task-no-owns", m[1], "Task has no owns: attribute.")
		}
		if !hasAttr(leafAttrRe(), task) {
			add(i+1, "task-no-leaf", m[1], "Task has no leaf: attribute.")
		}
	}
}

// shapePhases flags each "### Phase N" section with no fenced gate command or no live check.
func shapePhases(lines []string, mask []bool, add func(int, string, string, string)) {
	for i, l := range lines {
		if mask[i] || !phaseHeadRe().MatchString(l) {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if !mask[j] && shapeHeadingRe().MatchString(lines[j]) {
				end = j
				break
			}
		}
		bodyLines := lines[i+1 : end]
		body := strings.Join(bodyLines, "\n")
		head := strings.TrimSpace(strings.TrimLeft(l, "# "))
		if !hasGateBlock(bodyLines) {
			add(i+1, "phase-no-gate", head, "Phase has no fenced gate command.")
		}
		if !liveCheckRe().MatchString(body) {
			add(i+1, "phase-no-live-check", head, "Phase has no live check.")
		}
	}
}

// printAdvisory appends the advisory rows after the main report; no rows print nothing.
func printAdvisory(dst io.Writer, rows []finding) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Advisory plan-shape checks: %d\n", len(rows))
	for _, r := range rows {
		fmt.Fprintf(&b, "  [%s] L%d: %s (%s)\n", r.Category, r.Line, r.Message, textutil.TruncateRunes(r.Matched, 80))
	}
	_, err := io.WriteString(dst, b.String())
	return err
}
