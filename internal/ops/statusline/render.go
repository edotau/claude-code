package statusline

import (
	"context"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// DefaultColumns is the fallback terminal width when COLUMNS is unset or invalid.
const DefaultColumns = 120

const (
	fullBarCells  = 10
	shortBarCells = 5
	separatorFull = " │ "
	separatorSlim = " | "
)

// ResolveColumns returns cols when positive, else parses the COLUMNS environment variable, else 120.
func ResolveColumns(cols int) int {
	if cols > 0 {
		return cols
	}
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return DefaultColumns
}

// Render formats a single-line ANSI/NO_COLOR-aware statusline fitting within cols (default 120).
func Render(in Input, state State, cols int) string {
	return RenderWithTheme(in, state, cols, ansi.DefaultTheme())
}

// RenderWithTheme formats a single-line statusline using the provided ansi.Theme and column budget.
func RenderWithTheme(in Input, state State, cols int, theme ansi.Theme) string {
	limit := ResolveColumns(cols)
	candidates := []string{
		buildLine(in, state, theme, 32, fullBarCells, 24, separatorFull),
		buildLine(in, state, theme, 24, shortBarCells, 18, separatorFull),
		buildLine(in, state, theme, 18, 0, 14, separatorSlim),
		buildLine(in, state, theme, 12, 0, 10, " "),
	}
	for _, line := range candidates {
		if ansi.VisibleLen(line) <= limit {
			return line
		}
	}
	return truncateANSI(candidates[len(candidates)-1], limit, theme.Enabled)
}

// Run decodes stdin, reads local read-only state, and writes the rendered statusline to w.
func Run(ctx context.Context, r io.Reader, w io.Writer, stateDir string) error {
	in, err := DecodeInput(r)
	if err != nil {
		in = Input{}
	}
	st := Read(ctx, stateDir)
	line := RenderWithTheme(in, st, 0, ansi.ThemeFor(w))
	_, writeErr := io.WriteString(w, line)
	return writeErr
}

func buildLine(
	in Input,
	state State,
	theme ansi.Theme,
	modelMax, barWidth, wsMax int,
	sep string,
) string {
	parts := make([]string, 0, 5)
	model := flattenSingleLine(textx.Truncate(compactModelID(in), modelMax))
	parts = append(parts, theme.Heading(model))
	parts = append(parts, formatContextSegment(in.Context(), barWidth, theme))
	parts = append(parts, formatSpendSegment(in, state, theme))
	if ws := compactWorkspacePath(in); ws != "" && wsMax > 0 {
		parts = append(parts, theme.Cyan(flattenSingleLine(textx.Truncate(ws, wsMax))))
	}
	parts = append(parts, formatProxySegment(state.Proxy, theme))
	return strings.Join(parts, sep)
}

func compactModelID(in Input) string {
	rawProfile, routed := sessionProfile()
	if id := modelSegment(in, rawProfile, routedModelPrefix(rawProfile, routed)); id != "" {
		return id
	}
	return "unknown"
}

func compactWorkspacePath(in Input) string {
	dir := strings.TrimSpace(in.Workspace.CurrentDir)
	if dir == "" {
		dir = strings.TrimSpace(in.CWD)
	}
	if dir == "" {
		dir = strings.TrimSpace(in.Workspace.ProjectDir)
	}
	if dir == "" {
		return ""
	}
	home, _ := os.UserHomeDir()
	return ShortPath(dir, home)
}

func formatContextSegment(ctx meter.Context, barCells int, theme ansi.Theme) string {
	pct := int(math.Round(ctx.Pct))
	pct = min(max(pct, 0), 100)
	pctText := strconv.Itoa(pct) + "%"
	if barCells <= 0 {
		return colorByPct(pct, "ctx:"+pctText, theme)
	}
	filled := min(max((pct*barCells+50)/100, 0), barCells)
	bar := "[" + strings.Repeat("█", filled) + strings.Repeat("░", barCells-filled) + "]"
	return colorByPct(pct, bar+" "+pctText, theme)
}

func colorByPct(pct int, s string, theme ansi.Theme) string {
	switch {
	case pct >= 85:
		return theme.Err(s)
	case pct >= 60:
		return theme.Warn(s)
	default:
		return theme.OK(s)
	}
}

func formatSpendSegment(in Input, state State, theme ansi.Theme) string {
	if state.HasLedger {
		if state.TodaySpend.USDMicros > 0 {
			return theme.OK(state.TodaySpend.USDMicros.FormatUSD())
		}
		if state.TodaySpend.ShadowMicros > 0 {
			return theme.Dim("$0.00 (~" + state.TodaySpend.ShadowMicros.FormatUSD() + ")")
		}
		return theme.Dim("$0.00")
	}
	if in.Cost.TotalCostUSD > 0 {
		micros := meter.MicroUSD(math.Round(in.Cost.TotalCostUSD * float64(meter.MicrosPerUSD)))
		return theme.Dim(micros.FormatUSD())
	}
	return theme.Dim("$0.00")
}

func formatProxySegment(p ProxyState, theme ansi.Theme) string {
	switch {
	case p.Alive:
		return theme.OK("proxy:up")
	case p.Present:
		return theme.Err("proxy:down")
	default:
		return theme.Dim("proxy:off")
	}
}

func flattenSingleLine(s string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
}

func truncateANSI(s string, maxCols int, colorEnabled bool) string {
	if maxCols <= 0 {
		return ""
	}
	plain := ansi.Strip(s)
	if utf8.RuneCountInString(plain) <= maxCols {
		return s
	}
	truncated := textx.Truncate(plain, maxCols)
	if !colorEnabled {
		return truncated
	}
	return truncated
}
