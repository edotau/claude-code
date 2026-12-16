//go:build darwin

package proc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Darwin kinfo_proc offsets past the ones liveness_darwin.go names: p_comm, then e_ppid and e_pgid in kp_eproc.
const (
	kernProcAll     = 0
	kernProcArgs2   = 49
	kinfoCommOffset = 243
	kinfoCommLen    = 17
	kinfoPPIDOffset = 560
	kinfoPGIDOffset = 564
)

// Snapshot answers process lookups for one walk straight from the kernel, without starting ps.
type Snapshot struct{}

// NewSnapshot returns a reader of the kernel's process table; darwin's sysctls take no deadline.
func NewSnapshot(context.Context) *Snapshot { return &Snapshot{} }

// Process is pid's row; false when it is gone or cannot be read.
func (*Snapshot) Process(pid int) (Process, bool) {
	var rec [kinfoProcSize]byte
	n, err := sysctl([]int32{ctlKern, kernProc, kernProcPID, int32(pid)}, rec[:])
	if err != nil || n < kinfoProcSize {
		return Process{}, false
	}
	p := kinfoRow(rec[:])
	if p.PID != pid {
		return Process{}, false
	}
	p.Command = command(rec[:])
	return p, true
}

// Children are ppid's direct children in PID order, read from one kernel table copy.
func (*Snapshot) Children(ppid int) []Process {
	all, err := sysctlGrow([]int32{ctlKern, kernProc, kernProcAll})
	if err != nil {
		return nil
	}
	var out []Process
	for off := 0; off+kinfoProcSize <= len(all); off += kinfoProcSize {
		rec := all[off : off+kinfoProcSize]
		if int(int32(binary.NativeEndian.Uint32(rec[kinfoPPIDOffset:]))) != ppid {
			continue
		}
		p := kinfoRow(rec)
		p.Command = command(rec)
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.PID - b.PID })
	return out
}

// kinfoRow decodes one kinfo_proc record's ids and elapsed time; the command is read separately.
func kinfoRow(rec []byte) Process {
	le := binary.NativeEndian
	return Process{
		PID:     int(int32(le.Uint32(rec[kinfoPIDOffset:]))),
		PPID:    int(int32(le.Uint32(rec[kinfoPPIDOffset:]))),
		PGID:    int(int32(le.Uint32(rec[kinfoPGIDOffset:]))),
		Elapsed: elapsed(time.Since(time.Unix(int64(le.Uint64(rec[0:8])), 0))),
	}
}

// command is the process's argv joined by spaces, as ps prints it; an unreadable argv falls back to p_comm.
func command(rec []byte) string {
	pid := int32(binary.NativeEndian.Uint32(rec[kinfoPIDOffset:]))
	if raw, err := sysctlGrow([]int32{ctlKern, kernProcArgs2, pid}); err == nil {
		if argv, ok := parseArgs2(raw); ok {
			return strings.Join(argv, " ")
		}
	}
	comm := rec[kinfoCommOffset : kinfoCommOffset+kinfoCommLen]
	if i := bytes.IndexByte(comm, 0); i >= 0 {
		comm = comm[:i]
	}
	return string(comm)
}

// parseArgs2 reads a kern.procargs2 record: argc, the exec path, NUL padding, then argv.
func parseArgs2(raw []byte) ([]string, bool) {
	if len(raw) <= 4 {
		return nil, false
	}
	argc := int(binary.NativeEndian.Uint32(raw))
	end := bytes.IndexByte(raw[4:], 0)
	if argc <= 0 || end < 0 {
		return nil, false
	}
	parts := strings.SplitN(strings.TrimLeft(string(raw[4+end:]), "\x00"), "\x00", argc+1)
	if len(parts) < argc {
		return nil, false
	}
	return parts[:argc], true
}

// elapsed formats a duration the way ps prints etime: [[dd-]hh:]mm:ss.
func elapsed(d time.Duration) string {
	s := max(int(d/time.Second), 0)
	days, hours, mins, secs := s/86400, s/3600%24, s/60%60, s%60
	switch {
	case days > 0:
		return fmt.Sprintf("%d-%02d:%02d:%02d", days, hours, mins, secs)
	case hours > 0:
		return fmt.Sprintf("%02d:%02d:%02d", hours, mins, secs)
	}
	return fmt.Sprintf("%02d:%02d", mins, secs)
}

// sysctl reads mib into buf and returns the byte count; a nil buf asks the kernel for the size it needs.
func sysctl(mib []int32, buf []byte) (int, error) {
	size := uintptr(len(buf))
	var dst unsafe.Pointer
	if len(buf) > 0 {
		dst = unsafe.Pointer(&buf[0])
	}
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(dst), uintptr(unsafe.Pointer(&size)), 0, 0)
	if errno != 0 {
		return int(size), errno
	}
	return int(size), nil
}

// sysctlGrow reads a variable-size sysctl, retrying when the value grew between the size query and the read.
func sysctlGrow(mib []int32) ([]byte, error) {
	for range 3 {
		n, err := sysctl(mib, nil)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n+n/8)
		n, err = sysctl(mib, buf)
		if err == nil {
			return buf[:n], nil
		}
		if !errors.Is(err, syscall.ENOMEM) {
			return nil, err
		}
	}
	return nil, syscall.ENOMEM
}
