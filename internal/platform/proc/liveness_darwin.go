//go:build darwin

package proc

import (
	"context"
	"encoding/binary"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// Darwin 64-bit kinfo_proc ABI: sizeof=648, kp_proc.p_starttime.tv_sec at offset 0 (int64), p_pid at offset 40 (int32).
const (
	ctlKern        = 1
	kernProc       = 14
	kernProcPID    = 1
	kinfoProcSize  = 648
	kinfoPIDOffset = 40
)

// startTimeOS reads the kernel process start time via sysctl, matching ps -o lstart= without forking.
func startTimeOS(_ context.Context, pid int) (string, error) {
	mib := [4]int32{ctlKern, kernProc, kernProcPID, int32(pid)}
	var buf [kinfoProcSize]byte
	size := uintptr(len(buf))
	_, _, errno := syscall.Syscall6(
		syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])),
		uintptr(len(mib)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
		0, 0,
	)
	if errno != 0 {
		return "", fmt.Errorf("read start time of PID %d: %w", pid, errno)
	}
	if size < kinfoPIDOffset+4 {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	gotPID := int32(binary.NativeEndian.Uint32(buf[kinfoPIDOffset : kinfoPIDOffset+4]))
	sec := int64(binary.NativeEndian.Uint64(buf[0:8]))
	if int(gotPID) != pid || sec <= 0 {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	return time.Unix(sec, 0).In(time.Local).Format(time.ANSIC), nil
}
