package hosttest

import "golang.org/x/sys/unix"

// cloneTree clones the whole src directory to the absent dst in one APFS copy-on-write call.
func cloneTree(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
