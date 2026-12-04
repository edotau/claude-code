// Package tui provides a stdlib-only ANSI dashboard renderer and screen helpers.
package tui

import (
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

// DefaultWidth is the default maximum column width for TUI panels and dashboards.
const DefaultWidth = 80

const (
	escClearScreen    = "\x1b[2J\x1b[H"
	escClearLine      = "\x1b[2K\r"
	escCursorHome     = "\x1b[H"
	escAltScreenEnter = "\x1b[?1049h"
	escAltScreenExit  = "\x1b[?1049l"
	escHideCursor     = "\x1b[?25l"
	escShowCursor     = "\x1b[?25h"
)

// Screen manages terminal escape sequences and theme output for a target io.Writer.
// All control escape helpers are no-ops when !ansi.ColorEnabled(Out).
type Screen struct {
	Out   io.Writer
	Width int
}

// NewScreen returns a Screen bound to out with DefaultWidth columns.
func NewScreen(out io.Writer) *Screen {
	if out == nil {
		out = io.Discard
	}
	return &Screen{Out: out, Width: DefaultWidth}
}

// ColorEnabled reports whether ANSI escapes and colors are active for this Screen.
func (s *Screen) ColorEnabled() bool {
	if s == nil || s.Out == nil {
		return false
	}
	return ansi.ColorEnabled(s.Out)
}

// Theme returns the ansi.Theme matching the current ColorEnabled state of Out.
func (s *Screen) Theme() ansi.Theme {
	if s == nil || s.Out == nil {
		return ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()}
	}
	return ansi.ThemeFor(s.Out)
}

// Clear erases the display and moves the cursor to the home position when ColorEnabled.
func (s *Screen) Clear() error { return Clear(s.writer()) }

// ClearLine erases the active line and returns the cursor to column 1 when ColorEnabled.
func (s *Screen) ClearLine() error { return ClearLine(s.writer()) }

// Home moves the cursor to row 1, column 1 when ColorEnabled.
func (s *Screen) Home() error { return Home(s.writer()) }

// MoveCursor moves the cursor to 1-based (row, col) when ColorEnabled.
func (s *Screen) MoveCursor(row, col int) error { return MoveCursor(s.writer(), row, col) }

// EnterAltScreen switches to the alternate screen buffer when ColorEnabled.
func (s *Screen) EnterAltScreen() error { return EnterAltScreen(s.writer()) }

// ExitAltScreen restores the primary screen buffer when ColorEnabled.
func (s *Screen) ExitAltScreen() error { return ExitAltScreen(s.writer()) }

// HideCursor hides the terminal cursor when ColorEnabled.
func (s *Screen) HideCursor() error { return HideCursor(s.writer()) }

// ShowCursor shows the terminal cursor when ColorEnabled.
func (s *Screen) ShowCursor() error { return ShowCursor(s.writer()) }

// WriteString writes plain or pre-styled text directly to the underlying writer.
func (s *Screen) WriteString(text string) (int, error) {
	return io.WriteString(s.writer(), text)
}

func (s *Screen) writer() io.Writer {
	if s == nil || s.Out == nil {
		return io.Discard
	}
	return s.Out
}

// Clear writes the clear-screen and cursor-home sequence to w if ansi.ColorEnabled(w).
func Clear(w io.Writer) error { return writeEscape(w, escClearScreen) }

// ClearLine writes the clear-line sequence to w if ansi.ColorEnabled(w).
func ClearLine(w io.Writer) error { return writeEscape(w, escClearLine) }

// Home moves the cursor to the top-left corner if ansi.ColorEnabled(w).
func Home(w io.Writer) error { return writeEscape(w, escCursorHome) }

// MoveCursor positions the cursor at 1-based row and col if ansi.ColorEnabled(w).
func MoveCursor(w io.Writer, row, col int) error {
	if w == nil || !ansi.ColorEnabled(w) {
		return nil
	}
	r := max(1, row)
	c := max(1, col)
	_, err := fmt.Fprintf(w, "\x1b[%d;%dH", r, c)
	return err
}

// EnterAltScreen enters the terminal alternate screen if ansi.ColorEnabled(w).
func EnterAltScreen(w io.Writer) error { return writeEscape(w, escAltScreenEnter) }

// ExitAltScreen exits the terminal alternate screen if ansi.ColorEnabled(w).
func ExitAltScreen(w io.Writer) error { return writeEscape(w, escAltScreenExit) }

// HideCursor hides the terminal cursor if ansi.ColorEnabled(w).
func HideCursor(w io.Writer) error { return writeEscape(w, escHideCursor) }

// ShowCursor restores the terminal cursor if ansi.ColorEnabled(w).
func ShowCursor(w io.Writer) error { return writeEscape(w, escShowCursor) }

func writeEscape(w io.Writer, seq string) error {
	if w == nil || !ansi.ColorEnabled(w) {
		return nil
	}
	_, err := io.WriteString(w, seq)
	return err
}
