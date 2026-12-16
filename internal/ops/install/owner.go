package install

import (
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// owner describes an existing file at an install target; ours means it belongs to the install of root.
type owner struct {
	exists     bool
	ours       bool
	link       bool
	dir        bool
	linkTarget string
	reason     string
}

// classify reports whether path exists and whether a symlink there resolves inside root (a plain file counts as ours).
func classify(root, path string) owner {
	info, err := os.Lstat(path)
	if err != nil {
		return owner{}
	}
	if info.IsDir() {
		return owner{exists: true, dir: true, reason: "target is a directory"}
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return owner{exists: true, ours: true, reason: "existing file"}
	}
	target, err := os.Readlink(path)
	if err != nil {
		return owner{exists: true, link: true, reason: "unreadable symlink: " + err.Error()}
	}
	abs := target
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(filepath.Dir(path), abs)
	}
	inside, err := fsx.Within(root, abs)
	o := owner{exists: true, link: true, linkTarget: target, ours: err == nil && inside}
	if o.ours {
		o.reason = "symlink into this repo"
	} else {
		o.reason = "symlink to " + target + " outside " + root + " (another install)"
	}
	return o
}
