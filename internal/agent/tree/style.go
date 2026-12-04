// style.go paints `agents tree` and `agents dashboard` with high-contrast colors from the "minimal" theme.

package tree

import (
	"cmp"
	"strings"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// tuiPalette holds precomputed SGR codes for the minimal high-contrast palette; zero-valued when colour is off.
type tuiPalette struct {
	on       bool
	header   string // bold luminous blue: section headers and repo paths
	colHead  string // bold readable slate: column name rows
	bar      string // dark slate bg + bright bold text: dashboard top bench bar
	sel      string // dark slate bg + bright bold text: selected dashboard row
	agent    string // bold bright text: agent, session and subagent names
	model    string // warm peach: model ids
	provider string // warm gold: providers and git branches
	muted    string // readable muted slate: metadata, tokens, times (never dim SGR)
	ok       string // bold bright green: running ●, passed ✔, live status
	warn     string // bold warm gold: quiet warnings and status notices
	err      string // bold soft rose: lost and error text
	fail     string // bold saturated red: the ✘ marker of a failed or lost dispatch
	lostPill string // rose alert bg + bold rose fg: unreaped lost badge
	tag      string // sage green: [repo]/[wt] tags and footer keycaps
	text     string // crisp off-white: task, activity and event body text
	think    string // soft lavender: thinking events in detail pane
	rule     string // visible border slate: horizontal rules
}

// paletteFor builds the minimal high-contrast palette when paint is non-empty, else an unstyled no-op palette.
func paletteFor(paint string) tuiPalette {
	if paint == "" {
		return tuiPalette{}
	}
	mode := theme.Look{}.Mode()
	minPal := theme.LoadPalettes().Powerline["minimal"]
	fg := func(hex string, bold bool) string { return ansi.FgSeq(mode, ansi.Hex(hex), bold) }
	bg := func(hex string) string { return ansi.BgSeq(mode, ansi.Hex(hex)) }
	slot := func(k, field, fallback string) string {
		if m := minPal[k]; m != nil && m[field] != "" {
			return m[field]
		}
		return fallback
	}
	sage := slot("cwd", "fg", "#9CC09F")
	gold := slot("branch", "fg", "#EED49F")
	peach := slot("model", "fg", "#F5A97F")
	blue := slot("context", "fg", "#8AADF4")
	rose := slot("tokens", "fg", "#E89B9E")
	green := slot("limit7d", "fg", "#A6DA95")
	bright := slot("effort", "fg", "#CAD3F5")
	slateBg := slot("effort", "bg", "#1E2A36")
	roseBg := slot("tokens", "bg", "#4A2A2D")
	return tuiPalette{
		on:       true,
		header:   fg(blue, true),
		colHead:  fg("#A5ADCB", true),
		bar:      bg(slateBg) + fg(bright, true),
		sel:      bg(slateBg) + fg("#F0F4FF", true),
		agent:    fg("#E6ECF8", true),
		model:    fg(peach, false),
		provider: fg(gold, false),
		muted:    fg("#A5ADCB", false),
		ok:       fg(green, true),
		warn:     fg(gold, true),
		err:      fg(rose, true),
		fail:     fg("#FF5F5F", true),
		lostPill: bg(roseBg) + fg(rose, true),
		tag:      fg(sage, false),
		text:     fg("#E6ECF8", false),
		think:    fg("#C89BD8", false),
		rule:     fg("#6E738D", false),
	}
}

// active returns p when on is true, else a zero-valued no-op palette for inactive rows.
func (p tuiPalette) active(on bool) tuiPalette {
	if on {
		return p
	}
	return tuiPalette{}
}

// wrap wraps s in seq + Reset when p is active and both seq and s are non-empty.
func (p tuiPalette) wrap(seq, s string) string {
	if !p.on || seq == "" || s == "" {
		return s
	}
	return seq + s + ansi.Reset
}

// cellSeq picks the semantic SGR code for fixed cell c of row r.
func (p tuiPalette) cellSeq(r row, c int, text string) string {
	if !p.on {
		return ""
	}
	switch r.level {
	case levelSession:
		return p.sessionCellSeq(c, text)
	case levelRun:
		return p.runCellSeq(c, text)
	case levelSubagent:
		return p.subagentCellSeq(c, text)
	case levelDispatch, levelJob:
		return p.jobCellSeq(c, text)
	}
	return ""
}

func (p tuiPalette) sessionCellSeq(c int, text string) string {
	switch c {
	case 0:
		return p.agent
	case 1:
		if text == statusActive || text == "busy" {
			return p.ok
		}
		if text == "waiting" {
			return p.warn
		}
		return p.muted
	case 3:
		return p.provider
	default:
		return p.muted
	}
}

func (p tuiPalette) runCellSeq(c int, text string) string {
	switch c {
	case 0:
		return p.header
	case 1:
		if text == statusRunning || text == "green" {
			return p.ok
		}
		return p.muted
	default:
		return p.muted
	}
}

func (p tuiPalette) subagentCellSeq(c int, text string) string {
	switch c {
	case 0:
		return p.glyphSeq(text)
	case 1:
		return p.agent
	case 2:
		return p.model
	default:
		return p.muted
	}
}

func (p tuiPalette) jobCellSeq(c int, text string) string {
	switch c {
	case 0:
		return p.glyphSeq(text)
	case colAgent:
		return p.agent
	case colModel:
		return p.model
	case colProv:
		return p.provider
	case colSince:
		if text == statusLost {
			return p.lostPill
		}
		if strings.HasPrefix(text, "⚠") {
			return p.warn
		}
		return p.muted
	default:
		return p.muted
	}
}

// glyphSeq maps a cell's status glyph to its high-contrast semantic color.
func (p tuiPalette) glyphSeq(cell string) string {
	switch {
	case strings.Contains(cell, "●"), strings.Contains(cell, "✔"):
		return p.ok
	case strings.Contains(cell, "✘"):
		return p.fail
	default:
		return p.muted
	}
}

// styleSection paints a repo header or "active dispatches (...)" header with inline status counts highlighted.
func (p tuiPalette) styleSection(s string) string {
	if !p.on || s == "" {
		return s
	}
	head, rest, ok := strings.Cut(s, " (")
	if !ok || !strings.HasSuffix(rest, ")") {
		return p.wrap(p.header, s)
	}
	inner := strings.TrimSuffix(rest, ")")
	parts := strings.Split(inner, " · ")
	for i, part := range parts {
		switch {
		case strings.HasSuffix(part, " running"):
			parts[i] = p.wrap(p.ok, part)
		case strings.HasSuffix(part, " quiet"):
			parts[i] = p.wrap(p.warn, part)
		case strings.HasSuffix(part, " lost"):
			parts[i] = p.wrap(p.err, part)
		default:
			parts[i] = p.wrap(p.muted, part)
		}
	}
	return p.wrap(p.header, head) + p.wrap(p.muted, " (") + strings.Join(parts, p.wrap(p.muted, " · ")) + p.wrap(p.muted, ")")
}

// styleTail paints a row's trailing text cell, giving [repo] tags a distinct sage highlight.
func (p tuiPalette) styleTail(level int, text string) string {
	if !p.on || text == "" {
		return text
	}
	if level == levelJob && strings.HasPrefix(text, "[") {
		if end := strings.IndexByte(text, ']'); end > 0 {
			return p.wrap(p.tag, text[:end+1]) + p.wrap(p.text, text[end+1:])
		}
	}
	if level == levelFree {
		if strings.HasPrefix(strings.TrimLeft(text, " "), "└─ ") {
			return p.wrap(p.text, text)
		}
		return p.wrap(p.muted, text)
	}
	return p.wrap(p.text, text)
}

// styleBar paints a full-width top bar (such as the dashboard bench header) on the minimal slate surface.
func (p tuiPalette) styleBar(line string, width int) string {
	if !p.on {
		return line
	}
	return p.bar + textutil.PadCells(line, width, false) + ansi.Reset
}

// styleFooter highlights key hints cleanly: key tokens in bold sage, labels in readable muted slate.
func (p tuiPalette) styleFooter(foot string, width int) string {
	clipped := textutil.TruncateCells(foot, width, "…")
	if !p.on {
		return clipped
	}
	parts := strings.Split(clipped, " · ")
	for i, seg := range parts {
		k, desc, ok := strings.Cut(seg, " ")
		if !ok {
			if seg == "live" {
				parts[i] = p.wrap(p.ok, seg)
			} else {
				parts[i] = p.wrap(p.muted, seg)
			}
			continue
		}
		parts[i] = p.wrap(ansi.Bold+p.tag, k) + " " + p.wrap(p.muted, desc)
	}
	return strings.Join(parts, p.wrap(p.rule, " · "))
}

// paintPaneLines styles a detail pane's rendered lines when paint is set, leaving plain lines untouched.
func paintPaneLines(lines []string, headCount, width int, paint string) []string {
	p := paletteFor(paint)
	if !p.on || len(lines) == 0 {
		return lines
	}
	out := make([]string, len(lines))
	last := len(lines) - 1
	for i, line := range lines {
		switch {
		case i == last:
			out[i] = p.styleFooter(line, width)
		case headCount > 0 && i == headCount-1:
			out[i] = p.wrap(p.rule, line)
		case i < headCount:
			out[i] = p.stylePaneHead(line)
		default:
			out[i] = p.stylePaneEvent(line)
		}
	}
	return out
}

func (p tuiPalette) stylePaneHead(line string) string {
	label, rest, ok := strings.Cut(line, "  ")
	if !ok || strings.HasPrefix(line, " ") {
		return p.wrap(p.text, line)
	}
	return p.wrap(p.header, label) + "  " + p.wrap(p.text, rest)
}

func (p tuiPalette) stylePaneEvent(line string) string {
	trimmed := strings.TrimLeft(line, " ")
	switch {
	case strings.HasPrefix(trimmed, "▸"):
		return p.wrap(p.header, line)
	case strings.HasPrefix(trimmed, "✓"):
		return p.wrap(p.ok, line)
	case strings.HasPrefix(trimmed, "✗"):
		return p.wrap(p.err, line)
	case strings.HasPrefix(trimmed, "∴"):
		return p.wrap(p.think, line)
	case strings.HasPrefix(trimmed, "↳"):
		return p.wrap(p.provider, line)
	default:
		return p.wrap(cmp.Or(p.text, p.muted), line)
	}
}
