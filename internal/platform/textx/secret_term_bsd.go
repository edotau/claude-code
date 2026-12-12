//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package textx

import (
	"syscall"
	"unsafe"
)

// getAttrs and setAttrs are this platform's termios ioctl requests.
const getAttrs, setAttrs = syscall.TIOCGETA, syscall.TIOCSETA

// IsTerminal succeeds only when the descriptor answers the termios query, which no pipe, file or /dev/null does.
func IsTerminal(fd uintptr) bool {
	var attrs syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, getAttrs, uintptr(unsafe.Pointer(&attrs)))
	return errno == 0
}
