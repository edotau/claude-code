package analyze

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const dirtyGitWait = 3 * time.Second

type fileStamp struct {
	modTime time.Time
	size    int64
}

// DirtySnapshot records the git root and (mtime, size) of already-dirty files before an edit pass.
type DirtySnapshot struct {
	Root   string
	before map[string]fileStamp
}

// SnapshotDirty captures currently dirty git paths under workdir so Touched returns only newly edited files.
func SnapshotDirty(ctx context.Context, workdir string) DirtySnapshot {
	if workdir == "" {
		return DirtySnapshot{}
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dirtyGitWait)
	defer cancel()
	out, err := proc.Git(gctx, workdir, "rev-parse", "--show-toplevel")
	if err != nil {
		return DirtySnapshot{}
	}
	root := strings.TrimSpace(out)
	if root == "" {
		return DirtySnapshot{}
	}
	files := gitDirtyRelPaths(gctx, root)
	stamps := make(map[string]fileStamp, len(files))
	for _, rel := range files {
		abs := filepath.Join(root, rel)
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			stamps[abs] = fileStamp{modTime: info.ModTime(), size: info.Size()}
		}
	}
	return DirtySnapshot{Root: root, before: stamps}
}

// Touched returns absolute paths created or modified in the git tree since SnapshotDirty was taken.
func (s DirtySnapshot) Touched(ctx context.Context) []string {
	if s.Root == "" {
		return nil
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dirtyGitWait)
	defer cancel()
	return s.TouchedFromRel(gitDirtyRelPaths(gctx, s.Root))
}

// TouchedFromRel filters a git-relative dirty list to only files created or modified since SnapshotDirty.
func (s DirtySnapshot) TouchedFromRel(relFiles []string) []string {
	if s.Root == "" || len(relFiles) == 0 {
		return nil
	}
	var touched []string
	for _, rel := range relFiles {
		abs := filepath.Join(s.Root, rel)
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			continue
		}
		prev, existed := s.before[abs]
		if !existed || !info.ModTime().Equal(prev.modTime) || info.Size() != prev.size {
			touched = append(touched, abs)
		}
	}
	return touched
}

func gitDirtyRelPaths(ctx context.Context, dir string) []string {
	entries, err := proc.GitNUL(ctx, dir, "status", "--porcelain", "-z")
	if err != nil {
		return nil
	}
	var files []string
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		files = append(files, e[3:])
		if e[0] == 'R' || e[0] == 'C' {
			i++ // -z puts a rename's source path in the next entry
		}
	}
	return files
}
