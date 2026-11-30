// Package helptext prints a verb's usage text in the `claude-code -h` palette.
package helptext

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// row is an indented command line: the left column ends at the first run of 2+ spaces (or the line, for a flag).
var row = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(\s{2,})(\S.*?)(\s{2,}\S.*)?$`) })

// Fprint writes text to w, painted when w is a terminal and NO_COLOR is unset; otherwise byte-identical.
func Fprint(w io.Writer, text string) {
	if !ansi.Enabled(w) {
		fmt.Fprint(w, text)
		return
	}
	fmt.Fprint(w, Paint(text))
}

// Paint colors text unconditionally: heads in the dim slot, row labels across the gradient in row order.
func Paint(text string) string {
	mode, stops, dim := theme.Theme()
	lines := strings.Split(text, "\n")
	var rows []int
	for i, l := range lines {
		if isRow(l) {
			rows = append(rows, i)
		}
	}
	rowRE := row()
	for n, i := range rows {
		m := rowRE.FindStringSubmatch(lines[i])
		frac := float64(n) / float64(max(len(rows)-1, 1))
		lines[i] = m[1] + ansi.Paint(mode, ansi.GradAt(stops, frac), m[2], true) + m[3]
	}
	for i, l := range lines {
		if isHead(l) {
			lines[i] = ansi.Paint(mode, dim, l, true)
		}
	}
	return strings.Join(lines, "\n")
}

// Page is a verb's help: synopsis, blurb, command rows (printed A-Z), flags and a trailing hint.
type Page struct {
	Usage, About string
	Commands     [][2]string
	Flags        *flag.FlagSet
	Hint         string
}

// Fprint renders p to w in the shared help layout, painted on a terminal.
func (p Page) Fprint(w io.Writer) {
	term := TermWidth(w)
	var secs []string
	if p.Usage != "" {
		secs = append(secs, clipLines("usage: "+strings.ReplaceAll(p.Usage, "\n", "\n       "), term))
	}
	if p.About != "" {
		var about []string
		wrapAt := 80
		if term > 0 {
			wrapAt = min(wrapAt, term)
		}
		for para := range strings.SplitSeq(p.About, "\n") {
			about = append(about, wrapRow("", para, 0, wrapAt)...)
		}
		secs = append(secs, strings.Join(about, "\n"))
	}
	flags := flagRows(p.Flags)
	cmds := slices.SortedStableFunc(slices.Values(p.Commands), func(a, b [2]string) int {
		return strings.Compare(a[0], b[0])
	})
	lw := 0
	for _, r := range append(slices.Clone(cmds), flags...) {
		lw = max(lw, textutil.DisplayWidth(r[0])+4)
	}
	lw = min(lw, 30)
	if len(cmds) > 0 {
		secs = append(secs, "COMMANDS\n"+rowsText(cmds, lw, term))
	}
	if len(flags) > 0 {
		secs = append(secs, "FLAGS\n"+rowsText(flags, lw, term))
	}
	if p.Hint != "" {
		secs = append(secs, clipLines(strings.TrimSuffix(p.Hint, "\n"), term))
	}
	Fprint(w, strings.Join(secs, "\n\n")+"\n")
}

// rowsText lays out rows under a shared label column, keeping 2+ spaces after an over-wide label.
func rowsText(rows [][2]string, lw, term int) string {
	var lines []string
	for _, r := range rows {
		label := "  " + r[0]
		w := max(lw, textutil.DisplayWidth(label)+2)
		lines = append(lines, Row(label, r[1], w, term)...)
	}
	return strings.Join(lines, "\n")
}

// TermWidth is w's column count when w is a terminal, 0 when piped: piped help stays complete for scripts and agents.
func TermWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok || !proc.IsTerminal(f) {
		return 0
	}
	if n := ansi.Columns(0); n > 0 {
		return n
	}
	n, _, err := proc.Size(int(f.Fd()))
	if err != nil {
		return 0
	}
	return max(n, 0)
}

// Row is one help row: a single line clipped to term on a terminal, wrapped at 80 with a hanging indent when term is 0.
func Row(label, desc string, labelWidth, term int) []string {
	if term <= 0 {
		return wrapRow(label, desc, labelWidth, 80)
	}
	return []string{clipLine(wrapRow(label, desc, labelWidth, math.MaxInt)[0], term)}
}

// clipLine ends a line wider than n columns in "...".
func clipLine(l string, n int) string {
	if n <= 3 {
		return textutil.TruncateCells(l, n, "")
	}
	return textutil.TruncateCells(l, n, "...")
}

// clipLines applies clipLine to every line of text; term 0 leaves text alone.
func clipLines(text string, term int) string {
	if term <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = clipLine(l, term)
	}
	return strings.Join(lines, "\n")
}

// Placeholder lets a flag.Value name its FLAGS placeholder; backticks are banned in usage strings, so this is the way.
type Placeholder interface {
	Placeholder() string
}

// nameFlag is a string flag whose help placeholder is NAME, not the generic "string".
type nameFlag string

func (n *nameFlag) String() string {
	if n == nil {
		return ""
	}
	return string(*n)
}
func (n *nameFlag) Set(s string) error  { *n = nameFlag(s); return nil }
func (n *nameFlag) Placeholder() string { return "NAME" }

// NameVar binds the flag name to *v as a NAME-placeholder string flag.
func NameVar(fs *flag.FlagSet, v *string, name, usage string) { fs.Var((*nameFlag)(v), name, usage) }

// listFlag is a repeatable string flag appending to *v; split also comma-splits each occurrence.
type listFlag struct {
	v           *[]string
	placeholder string
	split       bool
}

func (l *listFlag) String() string {
	if l == nil || l.v == nil {
		return ""
	}
	return strings.Join(*l.v, ",")
}

func (l *listFlag) Placeholder() string { return l.placeholder }

func (l *listFlag) Set(s string) error {
	if l.split {
		*l.v = append(*l.v, strings.Split(s, ",")...)
	} else {
		*l.v = append(*l.v, s)
	}
	return nil
}

// ListVar binds the repeatable flag name to *v with the given FLAGS placeholder; split comma-splits each value.
func ListVar(fs *flag.FlagSet, v *[]string, name, placeholder, usage string, split bool) {
	fs.Var(&listFlag{v: v, placeholder: placeholder, split: split}, name, usage)
}

// IsRepeatable marks a flag that collects one value per use.
func (l *listFlag) IsRepeatable() bool { return true }

// shorthandPrefix marks a one-letter alias; its row folds into the long flag's as "-p, --profile NAME".
const shorthandPrefix = "shorthand for --"

// flagRows turns fs's flags into one {label, description} row each, in VisitAll order.
func flagRows(fs *flag.FlagSet) [][2]string {
	if fs == nil {
		return nil
	}
	short := map[string]string{}
	fs.VisitAll(func(f *flag.Flag) {
		if long, ok := strings.CutPrefix(f.Usage, shorthandPrefix); ok && len(f.Name) == 1 && fs.Lookup(long) != nil {
			short[long] = f.Name
		}
	})
	var rows [][2]string
	fs.VisitAll(func(f *flag.Flag) {
		if long, ok := strings.CutPrefix(f.Usage, shorthandPrefix); ok && short[long] == f.Name {
			return
		}
		if internalFlag(f) {
			return
		}
		name, usage := flag.UnquoteUsage(f)
		if p, ok := f.Value.(Placeholder); ok {
			name = p.Placeholder()
		}
		rows = append(rows, [2]string{flagLabel(f, name, short[f.Name]), withDefault(f, usage)})
	})
	return rows
}

// internalPrefix marks a flag the parser keeps but -h and empty-prefix completion omit.
const internalPrefix = "internal: "

// internalFlag reports a plumbing flag: its usage starts with internalPrefix.
func internalFlag(f *flag.Flag) bool { return strings.HasPrefix(f.Usage, internalPrefix) }

// flagLabel renders "-s, --long NAME": alias is the flag's one-letter shorthand, name its value placeholder.
func flagLabel(f *flag.Flag, name, alias string) string {
	label := "--" + f.Name
	if len(f.Name) == 1 {
		label = "-" + f.Name
	}
	if alias != "" {
		label = "-" + alias + ", " + label
	}
	if name != "" {
		label += " " + name
	}
	return label
}

// withDefault appends " (default X)" to usage unless the default is zero-ish or usage already names one.
func withDefault(f *flag.Flag, usage string) string {
	switch f.DefValue {
	case "", "0", "false", "0s", "[]":
		return usage
	}
	if strings.Contains(usage, "(default") {
		return usage
	}
	if fmt.Sprintf("%T", f.Value) == "*flag.stringValue" {
		return usage + fmt.Sprintf(" (default %q)", f.DefValue)
	}
	return usage + fmt.Sprintf(" (default %v)", f.DefValue)
}

// isRow: an indented label with a description column, or a bare flag line (`  -name type`) from PrintDefaults.
func isRow(l string) bool {
	if isTableHead(l) {
		return false
	}
	m := row().FindStringSubmatch(l)
	if m == nil || len(m[1]) > 4 {
		return false
	}
	return m[3] != "" || strings.HasPrefix(m[2], "-")
}

// isTableHead: an indented column-header line, two or more all-caps columns (PROVIDER  PROTOCOL  AUTH).
func isTableHead(l string) bool {
	m := row().FindStringSubmatch(l)
	if m == nil || m[3] == "" || len(m[1]) > 4 {
		return false
	}
	return allCaps(strings.TrimSpace(l))
}

// allCaps: ToUpper leaves t unchanged and t holds an ASCII capital.
func allCaps(t string) bool {
	return strings.ToUpper(t) == t && strings.ContainsFunc(t, func(r rune) bool { return r >= 'A' && r <= 'Z' })
}

// isHead: an unindented all-caps section title (FLAGS, EXAMPLES:), never a usage line.
func isHead(l string) bool {
	if isTableHead(l) {
		return true
	}
	t := strings.TrimSuffix(strings.TrimSpace(l), ":")
	return t != "" && l[0] != ' ' && allCaps(t)
}

// wrapRow pads label to labelWidth and wraps desc at word boundaries; a word longer than the space overflows its line.
func wrapRow(label, desc string, labelWidth, width int) []string {
	first := textutil.PadCells(label, labelWidth, false)
	col := textutil.DisplayWidth(first)
	var lines []string
	cur := first
	empty := true
	for w := range strings.FieldsSeq(desc) {
		if !empty && textutil.DisplayWidth(cur)+1+textutil.DisplayWidth(w) > width {
			lines = append(lines, cur)
			cur, empty = strings.Repeat(" ", col), true
		}
		if !empty {
			cur += " "
		}
		cur += w
		empty = false
	}
	return append(lines, cur)
}

// DocsFlag is the flag every wrapped-CLI verb takes to print the wrapped binary's own help.
const DocsFlag = "--docs"

// WrappedDocs runs `bin --help` attached to the terminal; the exit code is the binary's.
func WrappedDocs(bin string) int {
	path, err := exec.LookPath(bin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude-code: %s is not on PATH; install it to read its docs\n", bin)
		return 1
	}
	cmd := exec.Command(path, "--help") //nolint:noctx // interactive help; nothing to cancel
	cmd.Env = proc.Drop(os.Environ(), proc.EnvKeepSet(nil), proc.ScrubDenyCredentials)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var ee *exec.ExitError
	if err := cmd.Run(); errors.As(err, &ee) {
		return ee.ExitCode()
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "claude-code: %s --help: %v\n", bin, err)
		return 1
	}
	return 0
}
