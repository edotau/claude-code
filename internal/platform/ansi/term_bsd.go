//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package ansi

import (
	"os"
	"syscall"
	"unsafe"
)

// isTerminal succeeds only when the descriptor answers the termios query, which no pipe, file or /dev/null does.
func isTerminal(f *os.File) bool {
	var attrs syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&attrs)))
	return errno == 0
}
