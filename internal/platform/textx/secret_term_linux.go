//go:build linux

package textx

import (
	"syscall"
	"unsafe"
)

// IsTerminal succeeds only when the descriptor answers the termios query, which no pipe, file or /dev/null does.
func IsTerminal(fd uintptr) bool {
	var attrs syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&attrs)))
	return errno == 0
}
