//go:build !unix && !windows

package paths

import "os"

// OwnerUID has no uid on this platform, so callers' owner checks refuse.
func OwnerUID(os.FileInfo) (int, bool) { return 0, false }

// LinkCount has no link count on this platform.
func LinkCount(*os.File) (uint64, bool) { return 0, false }
