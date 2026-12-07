package tui

import (
	"io"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	minWidth      = 20
	maxPanelWidth = 140
	panelIndent   = "  "
	emptyRowText  = "(none)"
)

var lineFlattener = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// Panel represents one titled status section in a terminal dashboard.
type Panel struct {
	PreDrawn bool     `json:"-"`
	Title    string   `json:"title"`
	Rows     []string `json:"rows,omitempty"`
	Status   string   `json:"status,omitempty"`
}

// Render preserves pre-drawn rows because truncating styled text can split escape sequences.
func (p Panel) Render(width int, theme ansi.Theme) string {
	limit := clampWidth(width, DefaultWidth, maxPanelWidth)
	var b strings.Builder
	writePanelHeader(&b, p.Title, p.Status, limit, theme)
	writePanelRule(&b, limit, theme)
	if len(p.Rows) == 0 {
		b.WriteString(panelIndent)
		b.WriteString(theme.Dim(emptyRowText))
		b.WriteByte('\n')
		return b.String()
	}
	rowLimit := max(1, limit-len(panelIndent))
	for _, raw := range p.Rows {
		if p.PreDrawn {
			b.WriteString(panelIndent)
			b.WriteString(raw)
			b.WriteByte('\n')
			continue
		}
		clean := cleanLine(raw)
		if clean == "" {
			continue
		}
		b.WriteString(panelIndent)
		b.WriteString(truncateLine(clean, rowLimit))
		b.WriteByte('\n')
	}
	return b.String()
}

// String renders the panel without ANSI styling at DefaultWidth.
func (p Panel) String() string {
	return p.Render(DefaultWidth, ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()})
}

// WriteTo writes the rendered panel to w using w's color policy.
func (p Panel) WriteTo(w io.Writer) (int64, error) {
	if w == nil {
		return 0, nil
	}
	theme := ansi.ThemeFor(w)
	n, err := io.WriteString(w, p.Render(DefaultWidth, theme))
	return int64(n), err
}

func clampWidth(width, def, maxW int) int {
	if width <= 0 {
		return def
	}
	if width > maxW {
		return maxW
	}
	if width < minWidth {
		return minWidth
	}
	return width
}

func writePanelHeader(b *strings.Builder, title, status string, limit int, theme ansi.Theme) {
	cleanTitle := cleanLine(title)
	if cleanTitle == "" {
		cleanTitle = "Panel"
	}
	cleanStatus := cleanLine(status)
	if cleanStatus == "" {
		b.WriteString(theme.Heading(textx.Truncate(cleanTitle, limit)))
		b.WriteByte('\n')
		return
	}
	badgePlain := "[" + cleanStatus + "]"
	badgeLen := utf8.RuneCountInString(badgePlain)
	titleLimit := max(4, limit-badgeLen-1)
	truncTitle := textx.Truncate(cleanTitle, titleLimit)
	titleLen := utf8.RuneCountInString(truncTitle)
	gap := max(1, limit-titleLen-badgeLen)
	b.WriteString(theme.Heading(truncTitle))
	b.WriteString(strings.Repeat(" ", gap))
	b.WriteString(styleStatusBadge(cleanStatus, badgePlain, theme))
	b.WriteByte('\n')
}

func writePanelRule(b *strings.Builder, limit int, theme ansi.Theme) {
	rule := strings.Repeat("-", limit)
	b.WriteString(theme.Dim(rule))
	b.WriteByte('\n')
}

func styleStatusBadge(status, badge string, theme ansi.Theme) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "ok", "healthy", "ready", "pass", "passed", "running", "active", "live", "landed", "open":
		return theme.OK(badge)
	case "warn", "warning", "degraded", "queued", "landing", "pending", "stale":
		return theme.Warn(badge)
	case "fail", "failed", "error", "err", "blocked", "ejected", "unhealthy", "down", "sealed":
		return theme.Err(badge)
	default:
		return theme.Dim(badge)
	}
}

func truncateLine(s string, maxRunes int) string {
	if ansi.VisibleLen(s) <= maxRunes {
		return s
	}
	return textx.Truncate(ansi.Strip(s), maxRunes)
}

func cleanLine(s string) string {
	return strings.TrimSpace(lineFlattener.Replace(s))
}
