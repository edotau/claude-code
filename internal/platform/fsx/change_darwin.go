package fsx

import (
	"os"
	"syscall"
)

// ChangeTime returns the inode change timestamp, or zero when it is unavailable.
func ChangeTime(info os.FileInfo) int64 {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return stat.Ctimespec.Sec*1e9 + stat.Ctimespec.Nsec
}
