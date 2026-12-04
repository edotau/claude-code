package ansi

import (
	"io"
	"os"
)

// Palette maps each semantic role to a Style.
type Palette struct {
	OK      Style
	Warn    Style
	Err     Style
	Dim     Style
	Bold    Style
	Cyan    Style
	Heading Style
}

// Theme binds a Palette and a gradient ramp to a colour decision made once per output stream.
type Theme struct {
	Enabled bool
	Palette Palette
	// Stops is the gradient ramp; empty, or Depth at DepthBasic, paints the Palette's 16-colour styles instead.
	Stops []RGB
	Depth Depth
}

// DefaultPalette is the harness colour scheme.
func DefaultPalette() Palette {
	return Palette{
		OK:      "32",
		Warn:    "33",
		Err:     "31",
		Dim:     "2",
		Bold:    "1",
		Cyan:    "36",
		Heading: "1;36",
	}
}

// DefaultTheme is the default palette with colour decided for os.Stdout.
func DefaultTheme() Theme {
	return ThemeFor(os.Stdout)
}

// ThemeFor is the default palette and the configured gradient, with colour decided by ColorEnabled(w).
func ThemeFor(w io.Writer) Theme {
	return Theme{Enabled: ColorEnabled(w), Palette: DefaultPalette(), Stops: configuredGradient(), Depth: DetectDepth()}
}

// Paint applies st under this theme's colour decision.
func (t Theme) Paint(st Style, s string) string { return st.Paint(s, t.Enabled) }

// OK styles success text.
func (t Theme) OK(s string) string { return t.Paint(t.Palette.OK, s) }

// Warn styles warning text.
func (t Theme) Warn(s string) string { return t.Paint(t.Palette.Warn, s) }

// Err styles error text.
func (t Theme) Err(s string) string { return t.Paint(t.Palette.Err, s) }

// Dim styles secondary text.
func (t Theme) Dim(s string) string { return t.Paint(t.Palette.Dim, s) }

// Bold styles emphasised text.
func (t Theme) Bold(s string) string { return t.Paint(t.Palette.Bold, s) }

// Cyan styles identifiers and paths: the ramp's first colour, or the Palette's cyan without a ramp.
func (t Theme) Cyan(s string) string {
	if t.hasGradient() {
		return t.Paint(fg(t.Depth, t.Stops[0], false), s)
	}
	return t.Paint(t.Palette.Cyan, s)
}

// headingGray is the bold muted gray of section heads; the legacy help used the same tone (#8A7E90).
var headingGray = RGB{0x8A, 0x7E, 0x90}

// Heading styles section titles in headingGray, or the Palette's heading style without a ramp.
func (t Theme) Heading(s string) string {
	if !t.hasGradient() {
		return t.Paint(t.Palette.Heading, s)
	}
	return t.Paint(fg(t.Depth, headingGray, true), s)
}
