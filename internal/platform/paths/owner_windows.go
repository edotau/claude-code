//go:build windows

package paths

import (
	"os"
	"syscall"
)

// OwnerUID has no uid on Windows, so callers' owner checks refuse.
func OwnerUID(os.FileInfo) (int, bool) { return 0, false }

// LinkCount is f's hard-link count from its open handle; false when the call fails.
func LinkCount(f *os.File) (uint64, bool) {
	var d syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &d) != nil {
		return 0, false
	}
	return uint64(d.NumberOfLinks), true
}
