//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package ansi

import "os"

// isTerminal has no stdlib termios query here, so a character device such as a Windows console counts as one.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
