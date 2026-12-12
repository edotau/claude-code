//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package textx

import (
	"syscall"
	"unsafe"
)

// echoOff clears ECHO on a terminal and returns the call that restores its previous attributes.
func echoOff(fd uintptr) (func(), error) {
	var prev syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, getAttrs, uintptr(unsafe.Pointer(&prev))); errno != 0 {
		return nil, errno
	}
	quiet := prev
	quiet.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, setAttrs, uintptr(unsafe.Pointer(&quiet))); errno != 0 {
		return nil, errno
	}
	return func() { _, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, setAttrs, uintptr(unsafe.Pointer(&prev))) }, nil
}
