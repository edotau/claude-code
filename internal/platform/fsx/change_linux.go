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
	return int64(stat.Ctim.Sec)*1e9 + int64(stat.Ctim.Nsec)
}
