package fsx

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var lockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

const (
	lockFileFailImmediately = 1
	lockFileExclusiveLock   = 2
	errorLockViolation      = syscall.Errno(33)
)

func tryAdvisoryLock(file *os.File, exclusive bool) (bool, error) {
	flags := uintptr(lockFileFailImmediately)
	if exclusive {
		flags |= lockFileExclusiveLock
	}
	var overlapped syscall.Overlapped
	result, _, err := lockFileEx.Call(file.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	runtime.KeepAlive(file)
	if result != 0 {
		return true, nil
	}
	if err == errorLockViolation {
		return false, nil
	}
	return false, err
}
