//go:build !darwin && !linux

package fsx

import "os"

// ChangeTime returns zero so callers verify content on platforms without an inode change timestamp.
func ChangeTime(os.FileInfo) int64 { return 0 }
