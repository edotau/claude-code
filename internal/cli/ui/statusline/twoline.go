package statusline

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// twoData is the payload facts the twoline style needs beyond values; zero fields drop their cell.
type twoData struct {
	model, effort string
	ctxPct        float64
	size, tokens  int
	hasCtx        bool
	week          int // 7d used percent; -1 when absent
}

// twoSeg is one painted cell: key picks its colors from the cfg.Gradient powerline theme ("" = no background).
type twoSeg struct {
	key, text, fg string // fg: fixed hex that overrides the ramp
	bold, dim     bool
	bare          bool // padding or the head gap: never takes a derived background
	track         bool // a bar's unfilled cells: the separator gray, so the colored fill reads as laid over it
}

// collectTwoline resolves model, effort, context and 7d from the payload.
func collectTwoline(in input) twoData {
	d := twoData{model: in.Model.DisplayName, week: limitsFromPayload(in)}
	if in.Effort != nil {
		d.effort = in.Effort.Level
	}
	d.fillContext(in)
	return d
}

// fillContext sets the context facts (percent, size, used tokens) from the payload's context_window.
func (d *twoData) fillContext(in input) {
	if cw := in.ContextWindow; cw != nil {
		d.hasCtx, d.size, d.tokens = true, cw.Size, cw.TotalInput
		transcript.RecordWindow(in.SessionID, cw.Size) // the Stop hook's context share uses this size
		d.ctxPct = float64(contextPct(in))
		if cw.UsedPercentage != nil {
			d.ctxPct = *cw.UsedPercentage
		}
	}
}

// twoBar is w cells of ━ split at pct percent, rounded (p*w+50)/100; one glyph keeps both parts level in any font.
func twoBar(pct float64, w int) (filled, track string) {
	n := (clampPct(int(pct+0.5))*w + 50) / 100
	return strings.Repeat("━", n), strings.Repeat("━", w-n)
}

// barSegs is "<label> <bar> <pct>%" as cells of key: the fill takes the ramp, the unfilled track the separator gray.
func barSegs(key, label string, pct float64, w int) []twoSeg {
	filled, track := twoBar(pct, w)
	return []twoSeg{{key: key, text: label + " " + filled}, {key: key, text: track, track: true},
		{key: key, text: fmt.Sprintf(" %d%%", clampPct(int(math.Round(pct))))}}
}

const twoSep = " · "

// tokenCount is n in whole thousands, a half rounding up (246.5k → 247k); a million and up keeps CompactCount.
func tokenCount(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	if k := (n + 500) / 1000; k < 1000 {
		return strconv.Itoa(k) + "k"
	}
	return textutil.CompactCount(int64(max(n, 1_000_000))) // 999.5k rounds up to 1M
}

// twolineRows builds row 1 after the head (provider, model, effort, velocity) and row 2 (context, tokens, 7d).
func twolineRows(v values) (row1, row2 []twoSeg) {
	d := v.two
	if v.provider != "" {
		row1 = append(row1, twoSeg{key: "cwd", text: v.provider})
	}
	row1 = appendSep(row1, twoSeg{key: "model", text: dropDatabricksClaude(cmp.Or(d.model, v.model)), bold: true})
	if d.effort != "" {
		row1 = append(row1, twoSeg{key: "effort", text: ":" + d.effort, dim: true})
	}
	row1 = appendVelocity(row1, v.adds, v.dels, v.baseKind)
	if d.hasCtx {
		toks := tokenCount(d.tokens) + "/" + tokenCount(d.size)
		row2 = appendSep(row2, barSegs("context", "ctx", d.ctxPct, 20)...)
		row2 = appendSep(row2, twoSeg{key: "tokens", text: toks})
	}
	if d.week >= 0 {
		row2 = appendSep(row2, barSegs("limit7d", "7d", float64(d.week), 10)...)
	}
	return row1, row2
}

// appendVelocity adds " | +A -D" after row 1's model and effort, omitting a zero side and the cell when both are 0.
func appendVelocity(row []twoSeg, adds, dels int, kind string) []twoSeg {
	if adds == 0 && dels == 0 {
		return row
	}
	row = append(row, twoSeg{key: "sep", text: sepPath})
	if adds != 0 {
		row = append(row, twoSeg{key: "add", text: "+" + strconv.Itoa(adds)})
	}
	if adds != 0 && dels != 0 {
		row = append(row, twoSeg{text: " "})
	}
	if dels != 0 {
		row = append(row, twoSeg{key: "del", text: "-" + strconv.Itoa(dels)})
	}
	if kind != "" {
		row = append(row, twoSeg{text: "·" + kind, dim: true})
	}
	return row
}

// appendSep appends s after a separator when row already has cells.
func appendSep(row []twoSeg, s ...twoSeg) []twoSeg {
	if len(row) > 0 {
		row = append(row, twoSeg{key: "sep", text: twoSep})
	}
	return append(row, s...)
}

// gray reports a cell painted in the separator color: a separator, or a bar's unfilled track.
func (s twoSeg) gray() bool { return s.key == "sep" || s.track }

// twoShade is how far a derived cell background darkens its ramp color toward black.
const twoShade = 0.8

// paintTwoRow sweeps the ramp across the row's runes; a cell the palette colors gets its themed fg and bg.
func paintTwoRow(row []twoSeg, th map[string]map[string]string, stops []ansi.RGB, mode string) string {
	total := 0
	for _, s := range row {
		total += textutil.DisplayWidth(s.text)
	}
	var b strings.Builder
	i := 0
	for _, s := range row {
		if bg := th[s.key]["bg"]; bg != "" {
			b.WriteString(ansi.BgSeq(mode, ansi.Hex(bg)))
		} else if len(th) == 0 && !s.bare { // ramp-only palette: back each cell with a dark shade of its ramp color
			mid := float64(i) + float64(textutil.DisplayWidth(s.text)-1)/2
			b.WriteString(ansi.BgSeq(mode, ansi.Mix(ansi.GradAt(stops, mid/float64(max(total-1, 1))), ansi.RGB{}, twoShade)))
		}
		gray := s.gray()
		if s.dim || gray {
			b.WriteString("\x1b[2m")
		}
		for _, r := range s.text {
			rgb := ansi.GradAt(stops, float64(i)/float64(max(total-1, 1)))
			if gray {
				rgb = ansi.Hex(cmp.Or(th["sep"]["fg"], "#CAD3F5"))
			} else if s.fg != "" {
				rgb = ansi.Hex(s.fg)
			} else if fg := th[s.key]["fg"]; fg != "" {
				rgb = ansi.Hex(fg)
			}
			b.WriteString(ansi.FgSeq(mode, rgb, s.bold))
			b.WriteString(string(r))
			if i++; r >= 0x80 { // the ramp spans cells, so a wide rune advances by its width
				i += textutil.DisplayWidth(string(r)) - 1
			}
		}
		b.WriteString(ansi.Reset)
	}
	return b.String()
}

// renderTwoline draws the two-row style, both rows left-packed so a resize clips only their ends.
func renderTwoline(v values, cfg config, pal theme.Palettes, stops []ansi.RGB, mode string) string {
	th := pal.Powerline[cfg.Gradient]
	row1, row2 := twolineRows(v)
	for i := range row1 {
		if k := row1[i].key; k == "add" || k == "del" {
			row1[i].fg = pal.Sem(k)
		}
	}
	out := paintTwoRow(row1, th, stops, mode)
	if head := promptHead(v, cfg, pal, stops, mode); head != "" {
		out = head + paintTwoRow([]twoSeg{{key: "sep", bare: true, text: sepPath}}, th, stops, mode) + out
	}
	if len(row2) == 0 {
		return out
	}
	return out + "\n" + paintTwoRow(row2, th, stops, mode)
}
