//go:build unix

package tui

import (
	"os"

	"golang.org/x/sys/unix"
)

// makeRaw puts fd into cbreak-like raw mode (no echo, byte-at-a-time read) and returns a restore func.
func makeRaw(f *os.File) (func(), bool) {
	if f == nil {
		return func() {}, false
	}
	fd := int(f.Fd())
	orig, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return func() {}, false
	}
	raw := *orig
	raw.Lflag &^= unix.ECHO | unix.ICANON | unix.IEXTEN
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &raw); err != nil {
		return func() {}, false
	}
	return func() { _ = unix.IoctlSetTermios(fd, ioctlWriteTermios, orig) }, true
}

// terminalWidth queries the TTY width for f, falling back to DefaultWidth.
func terminalWidth(w any) int {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return DefaultWidth
	}
	ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 {
		return DefaultWidth
	}
	return max(DefaultWidth, min(int(ws.Col), 140))
}
