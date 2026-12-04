package shim

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// procParent is pid's parent pid and short command name from the kernel process table.
func procParent(pid int) (int, string, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, "", err
	}
	return int(kp.Eproc.Ppid), unix.ByteSliceToString(kp.Proc.P_comm[:]), nil
}

// procArgv is pid's argv from kern.procargs2: argc, the exec path, NUL padding, then argv.
func procArgv(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) <= 4 {
		return nil, errors.New("procargs2: short record")
	}
	argc := int(binary.NativeEndian.Uint32(raw))
	end := bytes.IndexByte(raw[4:], 0)
	if argc <= 0 || end < 0 {
		return nil, errors.New("procargs2: no argv")
	}
	parts := strings.SplitN(strings.TrimLeft(string(raw[4+end:]), "\x00"), "\x00", argc+1)
	if len(parts) < argc {
		return nil, errors.New("procargs2: truncated argv")
	}
	return parts[:argc], nil
}

func execve(path string, argv, env []string) error { return syscall.Exec(path, argv, env) }
