package loop

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Caps for the automatic reviewer context: each item is cut with a note; the four plus framing fit the 24 KiB total.
const (
	ctxFraming    = 512 // file title and the four "## name" headings
	ctxPlanCap    = 8<<10 - ctxFraming
	ctxSubtreeCap = 8 << 10
	ctxRulesCap   = 4 << 10
	ctxPriorCap   = 4 << 10
)

var taskTrailerRE = regexp.MustCompile(`(?m)^Task:[ \t]*(\d{4}-\d\d-\d\d-\S+)[ \t]+(.+?)[ \t]*$`)

// ctxItem is one named block of the automatic reviewer context.
type ctxItem struct{ name, text string }

// capText cuts s to n bytes at a line boundary and says so; a short s is returned as is.
func capText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	note := fmt.Sprintf("\n…(truncated from %d bytes)\n", len(s))
	room := max(0, n-len(note)) // the notice fits inside the cap, so n is never exceeded
	cut := strings.LastIndexByte(s[:room], '\n')
	if cut <= 0 {
		cut = room
	}
	return s[:cut] + note
}

// autoContext builds the plan task, subtree_index, owning rules and prior findings a reviewer reads before the diff.
func (d *reviewLoop) autoContext(ctx context.Context, base string) []ctxItem {
	files, _ := diffFiles(ctx, d.cwd, base)
	items := []ctxItem{
		{"plan task", d.planContext(ctx, base)},
		{"subtree_index", d.subtreeContext(files)},
		{"owning rules", d.rulesContext(files)},
		{"prior findings", d.priorContext()},
	}
	caps := []int{ctxPlanCap, ctxSubtreeCap, ctxRulesCap, ctxPriorCap}
	for i := range items {
		items[i].text = capText(items[i].text, caps[i])
	}
	return items
}

// planContext is the task line and enclosing Phase section of each plan task a commit in base..HEAD names.
func (d *reviewLoop) planContext(ctx context.Context, base string) string {
	msgs, err := ctxGit(ctx, d.root, "log", base+"..HEAD", "--format=%B")
	if err != nil {
		return ""
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, m := range taskTrailerRE.FindAllStringSubmatch(msgs, -1) {
		key := m[1] + " " + m[2]
		if seen[key] {
			continue
		}
		seen[key] = true
		b.WriteString(planSection(filepath.Join(plans.Home(d.root), m[1]+".md"), m[2]))
	}
	return b.String()
}

func ctxGit(ctx context.Context, root string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...).Output()
	return string(out), err
}

// planSection is the task's lines and the nearest heading's section from the plan file; "" when it has neither.
func planSection(file, id string) string {
	p, err := plans.Parse(file)
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(raw), "\n")
	i := slices.IndexFunc(p.Tasks, func(t plans.Task) bool { return t.ID == id })
	if i < 0 {
		return ""
	}
	t := p.Tasks[i]
	end := min(t.End+1, len(lines))
	out := fmt.Sprintf("plan %s, task %s:\n%s\n", filepath.Base(file), id, strings.Join(lines[t.Start:end], "\n"))
	start, level := -1, 0
	for j := t.Start; j >= 0; j-- {
		if lv := headingLevel(lines[j]); lv > 0 {
			start, level = j, lv
			break
		}
	}
	if start < 0 {
		return out
	}
	stop := len(lines)
	for j := start + 1; j < len(lines); j++ {
		if lv := headingLevel(lines[j]); lv > 0 && lv <= level {
			stop = j
			break
		}
	}
	return out + "section:\n" + strings.Join(lines[start:stop], "\n") + "\n"
}

func headingLevel(line string) int {
	n := len(line) - len(strings.TrimLeft(line, "#"))
	if n == 0 || n > 6 || len(line) <= n || line[n] != ' ' {
		return 0
	}
	return n
}

// subtreeContext is plans.Partition's subtree_index (interface, side effects, importers) for the changed Go dirs.
func (d *reviewLoop) subtreeContext(files []string) string {
	var dirs []string
	for _, f := range files {
		if path.Ext(f) == ".go" {
			dirs = append(dirs, path.Dir(f))
		}
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	if len(dirs) == 0 {
		return ""
	}
	res, err := plans.Partition(d.root, dirs)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range res.SubtreeIdx {
		fmt.Fprintf(&b, "%s: %s\n", c.Path, c.Summary)
		for _, l := range []struct {
			name string
			vals []string
			max  int
		}{{"interface", c.Interface, 12}, {"side_effects", c.SideEffects, 6}, {"key_files", c.KeyFiles, 8}} {
			if len(l.vals) > 0 {
				fmt.Fprintf(&b, "  %s: %s\n", l.name, strings.Join(l.vals[:min(len(l.vals), l.max)], " "))
			}
		}
	}
	return b.String()
}

// rulesContext is the heading and first lines of each rule section whose paths: globs match a changed file.
func (d *reviewLoop) rulesContext(files []string) string {
	abs := make([]string, len(files))
	for i, f := range files {
		abs[i] = filepath.Join(d.root, f)
	}
	hits, err := instruction.QueryPath(paths.ConfigDir(), d.cwd, abs, nil, false) // rules live in the config dir, not the repo
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s → %s\n", h.File, h.Heading)
		body := strings.Split(strings.TrimSpace(h.Body), "\n")
		for _, l := range body[:min(len(body), 3)] {
			fmt.Fprintf(&b, "  %s\n", strings.TrimSpace(l))
		}
	}
	return b.String()
}

// priorContext lists every earlier round's findings with how each was resolved, so settled items are not re-raised.
func (d *reviewLoop) priorContext() string {
	var b strings.Builder
	for _, r := range d.st.Rounds {
		for _, f := range r.Findings {
			how := cmp.Or(f.Resolution, "open")
			if f.Cite != "" {
				how += " " + f.Cite
			}
			fmt.Fprintf(&b, "r%d %s:%d %s %s (%s)\n", r.N, f.File, f.Line, f.Severity, oneLine(f.Claim), how)
		}
	}
	return b.String()
}

// contextFile writes the automatic block to a temp file to attach in front of any --context files; "" when empty.
func contextFile(items []ctxItem) (string, func(), error) {
	var b strings.Builder
	for _, it := range items {
		if strings.TrimSpace(it.text) != "" {
			fmt.Fprintf(&b, "## %s\n%s\n", it.name, it.text)
		}
	}
	if b.Len() == 0 {
		return "", func() {}, nil
	}
	dir, err := os.MkdirTemp("", "review-context-")
	if err != nil {
		return "", func() {}, err
	}
	f := filepath.Join(dir, "review-context.md")
	body := "# Review context (automatic): the plan task, changed packages' contracts, owning rules and earlier findings\n\n" + b.String()
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", func() {}, err
	}
	return f, func() { _ = os.RemoveAll(dir) }, nil
}

// contextSizes is the dry-run line: each item's byte size after capping.
func contextSizes(items []ctxItem) string {
	parts := make([]string, len(items))
	total := 0
	for i, it := range items {
		parts[i] = fmt.Sprintf("%s %d B", it.name, len(it.text))
		total += len(it.text)
	}
	return fmt.Sprintf("auto context: %s; total %d B of %d B", strings.Join(parts, ", "), total, 24<<10)
}
