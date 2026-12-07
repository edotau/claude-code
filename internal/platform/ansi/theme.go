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

// MinimalGradient is the ramp of the agent views; the configured ramp stays everywhere else.
const MinimalGradient = "minimal"

// ThemeNamed is ThemeFor with the named ramp in place of the configured one; an unknown name keeps the configured one.
func ThemeNamed(w io.Writer, gradient string) Theme {
	t := ThemeFor(w)
	if stops, ok := GradientStops(gradient); ok {
		t.Stops = stops
	}
	return t
}

// Role is what a cell of an agent view means; each role has one colour of the minimal palette.
type Role int

// Cell roles of the agent views.
const (
	RoleAgent Role = iota
	RoleModel
	RoleProvider
	RoleMuted
	RoleRule
	RoleRunning
	RoleOK
	RoleFail
)

// Role paints s for its role: the minimal palette on a colour terminal, the nearest basic style without one.
func (t Theme) Role(r Role, s string) string {
	if t.Depth == DepthBasic {
		basic := [...]Style{t.Palette.Bold, t.Palette.Cyan, t.Palette.Warn, t.Palette.Dim, t.Palette.Dim,
			t.Palette.Cyan, t.Palette.OK, t.Palette.Err}
		return t.Paint(basic[r], s)
	}
	rgb := [...]RGB{{0xE6, 0xEC, 0xF8}, {0xF5, 0xA9, 0x7F}, {0xEE, 0xD4, 0x9F}, {0xA5, 0xAD, 0xCB}, {0x6E, 0x73, 0x8D},
		{0x8A, 0xAD, 0xF4}, {0xA6, 0xDA, 0x95}, {0xFF, 0x5F, 0x5F}}
	bold := r == RoleAgent || r == RoleRunning || r == RoleFail
	return t.Paint(fg(t.Depth, rgb[r], bold), s)
}
