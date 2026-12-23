package analyze

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const dirtyGitWait = 3 * time.Second

type fileStamp struct {
	modTime time.Time
	size    int64
	mode    os.FileMode
	index   string
	digest  [sha256.Size]byte
}

// DirtySnapshot records the git root and (mtime, size) of already-dirty files before an edit pass.
type DirtySnapshot struct {
	Root     string
	before   map[string]fileStamp
	head     string
	complete bool
	baseline bool
	Files    []string
}

// SnapshotDirty captures currently dirty git paths under workdir so Touched returns only newly edited files.
func SnapshotDirty(ctx context.Context, workdir string) DirtySnapshot {
	root, err := paths.RepoRoot(workdir)
	if err != nil || root == "" {
		return DirtySnapshot{}
	}
	gctx, cancel := context.WithTimeout(ctx, dirtyGitWait)
	defer cancel()
	snapshot := DirtySnapshot{Root: root, before: make(map[string]fileStamp)}
	cmd := exec.CommandContext(gctx, "git", "--no-optional-locks", "status", "--porcelain=v2", "-z", "--branch",
		"--no-renames", "--untracked-files=all", "--no-ahead-behind")
	cmd.Dir, cmd.WaitDelay = root, dirtyGitWait
	var output statusBuffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return snapshot
	}
	snapshot.baseline = true
	hasher := sha256.New()
	remaining, ok := int64(16<<20), true
	for record := range strings.SplitSeq(output.data.String(), "\x00") {
		if after, found := strings.CutPrefix(record, "# branch.oid "); found {
			snapshot.head = after
		}
		if record == "" || strings.HasPrefix(record, "# ") {
			continue
		}
		if len(snapshot.Files) >= 2048 || gctx.Err() != nil {
			snapshot.baseline, ok = false, false
			break
		}
		if !snapshot.capture(record, &remaining, hasher) {
			ok = false
		}
	}
	snapshot.complete = ok && snapshot.baseline && snapshot.head != ""
	return snapshot
}

type statusBuffer struct{ data strings.Builder }

func (buf *statusBuffer) Write(data []byte) (int, error) {
	if buf.data.Len()+len(data) >= 2<<20 {
		return 0, errors.New("workspace status exceeds snapshot budget")
	}
	return buf.data.Write(data)
}

func (snapshot *DirtySnapshot) capture(record string, remaining *int64, hasher hash.Hash) bool {
	rel, untracked := strings.CutPrefix(record, "? ")
	if !untracked {
		var valid bool
		rel, valid = statusRecordPath(record)
		if !valid {
			snapshot.baseline = false
			return false
		}
	}
	if !filepath.IsLocal(rel) {
		snapshot.baseline = false
		return false
	}
	abs := filepath.Join(snapshot.Root, rel)
	stamp := fileStamp{index: record[:len(record)-len(rel)]}
	fingerprinted := true
	info, err := os.Lstat(abs)
	switch {
	case errors.Is(err, os.ErrNotExist) && !untracked:
	case err != nil:
		snapshot.baseline = false
		return false
	default:
		stamp.mode, stamp.size, stamp.modTime = info.Mode(), info.Size(), info.ModTime()
		fingerprinted = stamp.fingerprint(abs, remaining, hasher)
	}
	snapshot.before[abs] = stamp
	snapshot.Files = append(snapshot.Files, rel)
	return fingerprinted
}

func statusRecordPath(record string) (string, bool) {
	for i := range 8 {
		field, rest, ok := strings.Cut(record, " ")
		if !ok || (i == 0 && field != "1") || (i == 2 && field != "N...") {
			return "", false
		}
		record = rest
	}
	return record, record != ""
}

var hashBufPool = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func (stamp *fileStamp) fingerprint(path string, remaining *int64, hasher hash.Hash) bool {
	if stamp.size > *remaining {
		return false
	}
	*remaining -= stamp.size
	if stamp.mode&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		stamp.digest = sha256.Sum256([]byte(target))
		return err == nil
	}
	if !stamp.mode.IsRegular() {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	buf := hashBufPool.Get().(*[32 << 10]byte)
	defer hashBufPool.Put(buf)
	hasher.Reset()
	count, err := io.CopyBuffer(hasher, io.LimitReader(file, stamp.size+1), buf[:])
	closeErr := file.Close()
	hasher.Sum(stamp.digest[:0])
	return err == nil && closeErr == nil && count == stamp.size
}

// Fingerprint hashes HEAD and every dirty file's path, state and content; ok is false when any of it went unread.
func (s DirtySnapshot) Fingerprint() (sum string, ok bool) {
	if !s.complete {
		return "", false
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", s.head)
	for _, path := range slices.Sorted(maps.Keys(s.before)) {
		stamp := s.before[path]
		fmt.Fprintf(h, "%s\x00%s\x00%v\x00%x\x00", path, stamp.index, stamp.mode, stamp.digest)
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func (s DirtySnapshot) Delta(after DirtySnapshot) (string, []string) {
	if !s.complete || !after.complete || s.Root != after.Root {
		return "unknown", nil
	}
	var delta []string
	for path, previous := range s.before {
		current, exists := after.before[path]
		if !exists || current.digest != previous.digest || current.mode != previous.mode || current.index != previous.index {
			delta = append(delta, RelPath(s.Root, path))
		}
	}
	for path := range after.before {
		if _, exists := s.before[path]; !exists {
			delta = append(delta, RelPath(s.Root, path))
		}
	}
	if len(delta) == 0 && s.head == after.head {
		return "unchanged", nil
	}
	slices.Sort(delta)
	return "changed", delta
}

// TouchedSince returns the git root and dirty files modified at or after since using a single git status call.
func TouchedSince(ctx context.Context, workdir string, since time.Time) (string, []string) {
	root, err := paths.RepoRoot(workdir)
	if err != nil || root == "" {
		return "", nil
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dirtyGitWait)
	defer cancel()
	files := gitDirtyRelPaths(gctx, root)
	var touched []string
	for _, rel := range files {
		abs := filepath.Join(root, rel)
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			continue
		}
		if !info.ModTime().Before(since) {
			touched = append(touched, abs)
		}
	}
	return root, touched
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
	if !s.baseline || s.Root == "" || len(relFiles) == 0 {
		return nil
	}
	var touched []string
	for _, rel := range relFiles {
		abs := filepath.Join(s.Root, rel)
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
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
	entries, err := proc.GitNUL(ctx, dir, "--no-optional-locks", "status", "--porcelain", "-z")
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
			i++
		}
	}
	return files
}
