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

// Theme binds a Palette to a colour decision made once per output stream.
type Theme struct {
	Enabled bool
	Palette Palette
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

// ThemeFor is the default palette with colour decided by ColorEnabled(w).
func ThemeFor(w io.Writer) Theme {
	return Theme{Enabled: ColorEnabled(w), Palette: DefaultPalette()}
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

// Cyan styles identifiers and paths.
func (t Theme) Cyan(s string) string { return t.Paint(t.Palette.Cyan, s) }

// Heading styles section titles.
func (t Theme) Heading(s string) string { return t.Paint(t.Palette.Heading, s) }
