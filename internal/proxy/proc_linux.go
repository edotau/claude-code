//go:build linux

package proxy

import "golang.org/x/sys/unix"

// A core_pattern pipe handler ignores RLIMIT_CORE; a non-dumpable process is never dumped, nor ptraced by its uid.
func init() { denyDump = func() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) } }
