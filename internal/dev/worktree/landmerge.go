package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// liveMerge is one landed path dirty in the live tree: the three-way merge of its live bytes with the lane's change.
type liveMerge struct {
	path     string
	data     []byte
	mode     os.FileMode
	conflict bool
	original liveFingerprint
}

// mergeDirtyPaths merges the lane's change into each landed path the live tree has edits in, keeping both sides.
func mergeDirtyPaths(ctx context.Context, main, from, to string, files []string) ([]liveMerge, error) {
	dirty, err := targetDirtyPaths(ctx, main)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "land-merge-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool { return !dirty[f] })
	blobs, err := batchBlobs(ctx, main, from, to, files)
	if err != nil {
		return nil, err
	}
	var out []liveMerge
	for i, f := range files {
		m, err := mergeOne(ctx, main, tmp, f, blobs[2*i:2*i+2])
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// mergeOne runs git merge-file over the live file and its batched base and lane sides; missing sides are empty.
func mergeOne(ctx context.Context, main, tmp, rel string, sides [][]byte) (liveMerge, error) {
	live := filepath.Join(main, filepath.FromSlash(rel))
	m := liveMerge{path: rel}
	ours, original, err := readLive(live, rel)
	if err != nil {
		return m, err
	}
	m.original, m.mode = original, 0o644
	if original.info != nil {
		m.mode = original.info.Mode().Perm()
	}
	args, err := writeSides(tmp, [][]byte{ours, sides[0], sides[1]})
	if err != nil {
		return m, err
	}
	cmd := gitCmd(ctx, "merge-file", "-p", "-L", "live tree", "-L", "base", "-L", "lane", args[0], args[1], args[2])
	m.data, err = cmd.Output()
	if code, isExit := asExitErr(err); isExit && code > 0 && code < 128 {
		m.conflict, err = true, nil // the exit status counts the conflicts; the merged text is still complete
	}
	if err != nil {
		return m, fmt.Errorf("git merge-file %s: %v; nothing changed: %w", rel, err, ErrLandRefused)
	}
	return m, nil
}

// liveFingerprint records identity, metadata and content before the land waits for index.lock.
type liveFingerprint struct {
	info os.FileInfo
	hash [sha256.Size]byte
}

// readLive snapshots a regular file or its absence, rejecting a file that changes while being read.
func readLive(live, rel string) ([]byte, liveFingerprint, error) {
	fi, err := os.Lstat(live)
	if os.IsNotExist(err) {
		return nil, liveFingerprint{}, nil
	}
	if err != nil {
		return nil, liveFingerprint{}, err
	}
	if !fi.Mode().IsRegular() {
		return nil, liveFingerprint{}, fmt.Errorf("%s is not a regular file in the live tree; nothing changed: %w", rel, ErrLandRefused)
	}
	ours, err := os.ReadFile(live)
	if err != nil {
		return nil, liveFingerprint{}, err
	}
	after, err := os.Lstat(live)
	if err != nil || !sameLiveInfo(fi, after) {
		return nil, liveFingerprint{}, fmt.Errorf("%s changed while reading the live tree; retry land: %w", rel, ErrLandRefused)
	}
	return ours, liveFingerprint{info: after, hash: sha256.Sum256(ours)}, nil
}

func sameLiveInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// verifyLiveMerges rechecks pre-lock snapshots under index.lock before any live-tree writes.
func verifyLiveMerges(main string, merges []liveMerge) error {
	for _, m := range merges {
		_, now, err := readLive(filepath.Join(main, filepath.FromSlash(m.path)), m.path)
		if err != nil || now.hash != m.original.hash || !sameLiveInfo(now.info, m.original.info) {
			return fmt.Errorf("%s changed while preparing land; nothing changed, retry land: %w", m.path, ErrLandRefused)
		}
	}
	return nil
}

// writeSides writes each side to its own file under tmp and returns the three paths.
func writeSides(tmp string, sides [][]byte) ([3]string, error) {
	var args [3]string
	for i, side := range sides {
		args[i] = filepath.Join(tmp, strconv.Itoa(i))
		if err := os.WriteFile(args[i], side, 0o600); err != nil {
			return args, err
		}
	}
	return args, nil
}

// batchBlobs reads both revisions of every path in one cat-file pass; absent paths have empty sides.
func batchBlobs(ctx context.Context, dir, from, to string, files []string) ([][]byte, error) {
	var objects []string
	for _, f := range files {
		objects = append(objects, from+":"+f, to+":"+f)
	}
	if len(objects) == 0 {
		return nil, nil
	}
	cmd := gitCmd(ctx, "-C", dir, "cat-file", "--batch", "-z")
	cmd.Stdin = strings.NewReader(strings.Join(objects, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w", err)
	}
	blobs := make([][]byte, len(objects))
	for i, object := range objects {
		blobs[i], out, err = nextBatchBlob(out, object)
		if err != nil {
			return nil, err
		}
	}
	return blobs, nil
}

// nextBatchBlob consumes one binary-safe batch response, including missing paths with embedded newlines.
func nextBatchBlob(out []byte, object string) (blob, rest []byte, err error) {
	if rest, missing := bytes.CutPrefix(out, []byte(object+" missing\n")); missing {
		return nil, rest, nil
	}
	header, data, ok := bytes.Cut(out, []byte{'\n'})
	fields := strings.Fields(string(header))
	if !ok || len(fields) != 3 {
		return nil, nil, fmt.Errorf("git cat-file --batch: malformed header %q", header)
	}
	n, err := strconv.Atoi(fields[2])
	if err != nil || n < 0 || n >= len(data) || data[n] != '\n' {
		return nil, nil, fmt.Errorf("git cat-file --batch: invalid size %q", fields[2])
	}
	if fields[1] == "blob" {
		blob = data[:n]
	}
	return blob, data[n+1:], nil
}

// zeroOID is the object id git's index-info reads as "remove this entry".
const zeroOID = "0000000000000000000000000000000000000000"

// fastForward edits a private index and the tree under index.lock, moves the branch, then installs the index.
func fastForward(ctx context.Context, main, from, to string, res *LandResult) error {
	files, err := laneFiles(ctx, main, from, to)
	if err != nil {
		return err
	}
	merges, err := mergeDirtyPaths(ctx, main, from, to, files)
	if err != nil {
		return err
	}
	ix, err := lockIndex(ctx, main)
	if err != nil {
		return err
	}
	defer ix.release()
	res.Unstaged = stagedAmong(ctx, main, merges) // read before the index changes
	if res.StagedSaved, err = saveStagedOnly(ctx, main, to, merges); err != nil {
		return fmt.Errorf("%v; nothing changed: %w", err, ErrLandRefused)
	}
	ctx = context.WithoutCancel(ctx) // from here a cancel must not leave the tree half written
	undo, err := snapshotTouched(ctx, main, files, merges)
	if err != nil {
		return fmt.Errorf("%v; nothing changed: %w", err, ErrLandRefused)
	}
	undo.private = ix.private
	if step, err := writeLandTree(ctx, main, from, to, files, merges, ix.private, undo); err != nil {
		return fmt.Errorf("%s failed, the branch did not move%s: %w", step, undo.restore(main), err)
	}
	// the compare-and-swap is the commit point: HEAD moves only once the private index and tree are complete
	if out, err := runGit(ctx, main, nil, "update-ref", "-m", "worktree land: fast-forward", "HEAD", to, from); err != nil {
		return fmt.Errorf("move the branch to %s: %v %s%s: %w", ShortOID(to), err, strings.TrimSpace(string(out)), undo.restore(main), ErrLandRefused)
	}
	if err := ix.install(); err != nil {
		return fmt.Errorf("the branch moved to %s but the index was not installed (%v); run `git read-tree HEAD` to match it: %w", ShortOID(to), err, ErrLandRefused)
	}
	noteMerges(res, merges)
	for _, k := range undo.kept {
		res.KeptUntracked = append(res.KeptUntracked, k.orig+" -> "+k.kept)
	}
	return nil
}

// writeLandTree edits the private index and the tree; on failure step names where.
func writeLandTree(ctx context.Context, main, from, to string, files []string, merges []liveMerge, index string, undo *landUndo) (step string, err error) {
	if err = syncIndex(ctx, main, from, to, merges, index); err != nil {
		return "the index update", err
	}
	if err = checkoutChanged(ctx, main, from, to, files, merges, index, undo); err != nil {
		return "the tree update", err
	}
	return "the tree update", writeMerges(main, merges)
}

// indexLock is git's index.lock held for a whole land, with the private index the land edits in its place.
type indexLock struct {
	index, lock, private string
	held                 bool
}

// indexLockWait is how long lockIndex retries a held index.lock (50 ms steps doubling to 500 ms); a var for tests.
var indexLockWait = 20 * time.Second

// lockIndex takes index.lock (O_EXCL, retried with backoff) and copies the index to a private file beside it.
func lockIndex(ctx context.Context, main string) (*indexLock, error) {
	out, err := runGit(ctx, main, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return nil, fmt.Errorf("locate the index: %v; nothing changed: %w", err, ErrLandRefused)
	}
	idx := strings.TrimSpace(string(out))
	ix := &indexLock{index: idx, lock: idx + ".lock", private: idx + ".land"}
	f, err := openLock(ctx, ix.lock)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	ix.held = true
	data, err := os.ReadFile(idx)
	if err == nil {
		err = os.WriteFile(ix.private, data, 0o644)
	}
	if err != nil {
		ix.release()
		return nil, fmt.Errorf("copy the index: %v; nothing changed: %w", err, ErrLandRefused)
	}
	return ix, nil
}

// openLock creates path exclusively, retrying while it exists; a lock held past indexLockWait leaves the lane queued.
func openLock(ctx context.Context, path string) (*os.File, error) {
	step, waited := 50*time.Millisecond, time.Duration(0)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("take %s: %v; nothing changed: %w", path, err, ErrLandRefused)
		}
		if waited >= indexLockWait {
			return nil, fmt.Errorf("index busy: %s is still held after %s (another git process or session is writing the index); the land has not happened and the lane stays queued, the next `worktree land` or drain retries it; nothing changed: %w", path, waited, errLandBusy)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(step):
		}
		waited += step
		step = min(step*2, 500*time.Millisecond)
	}
}

// install renames the private index over the real one while the lock is still held.
func (ix *indexLock) install() error { return os.Rename(ix.private, ix.index) }

// release drops the private index (if not installed) and the lock.
func (ix *indexLock) release() {
	if !ix.held {
		return
	}
	ix.held = false
	_ = os.Remove(ix.private)
	_ = os.Remove(ix.lock)
}

// savedPath is one path's bytes before the land; kind is "file", "link" or "absent" (a directory is not saved).
type savedPath struct {
	rel, kind, target string
	data              []byte
	mode              os.FileMode
}

// landUndo is the touched paths before the land; the shared index is never rewritten, the private copy is dropped.
type landUndo struct {
	private string
	paths   []savedPath
	kept    []keptMove // untracked files moved aside; put back when the land is undone
}

// snapshotTouched saves rollback bytes, then verifies dirty merge inputs under index.lock before any tree writes.
func snapshotTouched(ctx context.Context, main string, files []string, merges []liveMerge) (*landUndo, error) {
	u := &landUndo{}
	for _, f := range files {
		sp := savedPath{rel: f, kind: "absent"}
		dest := filepath.Join(main, filepath.FromSlash(f))
		if fi, err := os.Lstat(dest); err == nil {
			switch {
			case fi.IsDir():
				continue
			case fi.Mode()&os.ModeSymlink != 0:
				sp.kind = "link"
				if sp.target, err = os.Readlink(dest); err != nil {
					return nil, fmt.Errorf("save %s: %w", f, err)
				}
			case fi.Mode().IsRegular():
				sp.kind, sp.mode = "file", fi.Mode().Perm()
				if sp.data, err = os.ReadFile(dest); err != nil {
					return nil, fmt.Errorf("save %s: %w", f, err)
				}
			default:
				continue
			}
		}
		u.paths = append(u.paths, sp)
	}
	return u, verifyLiveMerges(main, merges)
}

// restore puts the saved paths back and drops the private index; returns error text: what was restored or failed.
func (u *landUndo) restore(main string) string {
	var failed []string
	for _, sp := range u.paths { // paths that did not exist go first: a file may have become a directory
		if sp.kind == "absent" {
			if err := removeFile(main, sp.rel); err != nil {
				failed = append(failed, sp.rel)
			}
		}
	}
	failed = append(failed, u.restoreKept()...)
	for _, sp := range u.paths {
		if sp.kind != "absent" && restorePath(main, sp) != nil {
			failed = append(failed, sp.rel)
		}
	}
	if u.private != "" {
		_ = os.Remove(u.private)
	}
	if len(failed) > 0 {
		return "; restoring left these as they are (compare with `git status`): " + strings.Join(failed, ", ")
	}
	return "; the tree is back as before the land and the index was not changed"
}

// restoreKept moves the kept untracked files back where they were; returns the ones it could not.
func (u *landUndo) restoreKept() (failed []string) {
	for _, k := range u.kept {
		if _, err := os.Lstat(k.orig); err != nil && os.Rename(k.kept, k.orig) != nil {
			failed = append(failed, k.orig)
		}
	}
	return failed
}

// restorePath rewrites one saved path, replacing an empty directory the land left in its place.
func restorePath(main string, sp savedPath) error {
	dest := filepath.Join(main, filepath.FromSlash(sp.rel))
	for dir := filepath.Dir(dest); dir != main && strings.HasPrefix(dir, main); dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
			_ = os.Remove(dir) // the land turned a directory into a file: the saved descendant needs the directory back
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(dest); err == nil && fi.IsDir() {
		if err := os.Remove(dest); err != nil {
			return err
		}
	}
	if sp.kind == "link" {
		_ = os.Remove(dest)
		return os.Symlink(sp.target, dest)
	}
	return paths.AtomicWrite(dest, sp.data, sp.mode)
}

// saveStagedOnly keeps staged bytes that differ from the live file in the git dir; returns "<path> -> <file>".
func saveStagedOnly(ctx context.Context, main, to string, merges []liveMerge) ([]string, error) {
	var saved []string
	for _, m := range merges {
		staged, err := runGit(ctx, main, nil, "cat-file", "blob", ":0:"+m.path)
		if err != nil {
			continue // not staged as a file: nothing only the index holds
		}
		if live, err := os.ReadFile(filepath.Join(main, filepath.FromSlash(m.path))); err == nil && bytes.Equal(live, staged) {
			continue
		}
		dir, err := runGit(ctx, main, nil, "rev-parse", "--path-format=absolute", "--git-path", "land-staged")
		if err != nil {
			return nil, fmt.Errorf("locate the staged-copy directory: %w", err)
		}
		dest := filepath.Join(strings.TrimSpace(string(dir)), ShortOID(to), filepath.FromSlash(m.path))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dest, staged, 0o600); err != nil {
			return nil, fmt.Errorf("keep the staged %s: %w", m.path, err)
		}
		saved = append(saved, m.path+" -> "+dest)
	}
	return saved, nil
}

// stagedAmong is the merged paths that have a staged change; syncIndex turns it into an unstaged one.
func stagedAmong(ctx context.Context, main string, merges []liveMerge) []string {
	out, err := runGit(ctx, main, nil, "diff", "--cached", "--name-only", "-z", "--no-renames")
	if err != nil {
		return nil
	}
	staged := textutil.SplitNUL(string(out))
	var hit []string
	for _, m := range merges {
		if slices.Contains(staged, m.path) {
			hit = append(hit, m.path)
		}
	}
	return hit
}

// syncIndex makes the index follow from..to; a merged path first takes its from entry so read-tree accepts it.
func syncIndex(ctx context.Context, main, from, to string, merges []liveMerge, index string) error {
	env := []string{"GIT_INDEX_FILE=" + index}
	if len(merges) > 0 {
		info, err := indexInfoAt(ctx, main, from, merges)
		if err != nil {
			return err
		}
		cmd := gitCmd(ctx, "-C", main, "update-index", "-z", "--index-info")
		cmd.Env = gitEnv(env...)
		cmd.Stdin = strings.NewReader(info)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git update-index: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	// -i: the index only; the files are written next, and a dirty one must not stop the merge
	if _, err := runGit(ctx, main, env, "read-tree", "-m", "-i", from, to); err != nil {
		return fmt.Errorf("git read-tree %s %s: %w (%s)", ShortOID(from), ShortOID(to), err, gitErrorDetail(err))
	}
	return nil
}

// indexInfoAt is NUL-separated --index-info records putting each merged path back to its entry at rev.
func indexInfoAt(ctx context.Context, main, rev string, merges []liveMerge) (string, error) {
	var b strings.Builder
	for _, m := range merges {
		out, err := runGit(ctx, main, nil, "--literal-pathspecs", "ls-tree", "-z", rev, "--", m.path)
		if err != nil {
			return "", fmt.Errorf("git ls-tree %s %s: %w", ShortOID(rev), m.path, err)
		}
		if meta, _, ok := strings.Cut(string(out), "\t"); ok {
			f := strings.Fields(meta) // mode type oid
			fmt.Fprintf(&b, "%s %s\t%s\x00", f[0], f[2], m.path)
		} else {
			fmt.Fprintf(&b, "0 %s\t%s\x00", zeroOID, m.path)
		}
	}
	return b.String(), nil
}

// entryTypes maps each of files that exists at to to its object type (blob, tree or commit).
func entryTypes(ctx context.Context, main, to string, files []string) (map[string]string, error) {
	out, err := runGit(ctx, main, nil, append([]string{"--literal-pathspecs", "ls-tree", "-z", to, "--"}, files...)...)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s: %w", ShortOID(to), err)
	}
	types := map[string]string{}
	for _, rec := range textutil.SplitNUL(string(out)) {
		if meta, name, ok := strings.Cut(rec, "\t"); ok {
			if f := strings.Fields(meta); len(f) == 3 {
				types[name] = f[1]
			}
		}
	}
	return types, nil
}

// checkoutChanged removes changed paths that are no file at to, then writes the lane's files (submodules are git's).
func checkoutChanged(ctx context.Context, main, from, to string, files []string, merges []liveMerge, index string, undo *landUndo) error {
	merged := map[string]bool{}
	for _, m := range merges {
		merged[m.path] = true
	}
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool { return merged[f] })
	if len(files) == 0 {
		return nil
	}
	types, err := entryTypes(ctx, main, to, files)
	if err != nil {
		return err
	}
	var write []string
	for _, f := range files {
		switch types[f] {
		case "blob":
			write = append(write, f)
		case "commit":
		default:
			if err := removeFile(main, f); err != nil {
				return err
			}
		}
	}
	if len(write) == 0 {
		return nil
	}
	if err := keepObstructions(ctx, main, from, to, write, undo); err != nil { // after every deletion: a directory the lane emptied is gone
		return err
	}
	cmd := gitCmd(ctx, "-C", main, "checkout-index", "-f", "-z", "--stdin")
	cmd.Env = gitEnv("GIT_INDEX_FILE=" + index)
	cmd.Stdin = strings.NewReader(strings.Join(write, "\x00") + "\x00")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git checkout-index: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// keptMove is an untracked file or symlink moved to kept because it sat where a landed path needs a directory.
type keptMove struct{ orig, kept string }

// keepObstructions moves untracked files and directories in the lane's way aside (in undo).
func keepObstructions(ctx context.Context, main, from, to string, rels []string, undo *landUndo) error {
	tracked, err := entryTypes(ctx, main, from, rels)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := keepPath(ctx, main, to, rel, tracked[rel] != "", undo); err != nil {
			return err
		}
	}
	return nil
}

// keepPath moves aside the first non-directory ancestor of rel, or rel itself unless git overwrites its file.
func keepPath(ctx context.Context, main, to, rel string, tracked bool, undo *landUndo) error {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		fi, err := os.Lstat(filepath.Join(main, filepath.FromSlash(sub)))
		last := i == len(parts)-1
		switch {
		case err != nil:
			return nil // nothing exists below a missing ancestor
		case fi.IsDir() && !last:
		case last && tracked && !fi.IsDir():
			return nil // git overwrites its own file
		default:
			return moveAside(ctx, main, to, sub, undo)
		}
	}
	return nil
}

// moveAside renames rel to <gitdir>/land-kept/<to>/<rel>.
func moveAside(ctx context.Context, main, to, rel string, undo *landUndo) error {
	dir, err := runGit(ctx, main, nil, "rev-parse", "--path-format=absolute", "--git-path", "land-kept")
	if err != nil {
		return fmt.Errorf("locate the kept-file directory: %w", err)
	}
	kept := filepath.Join(strings.TrimSpace(string(dir)), ShortOID(to), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		return err
	}
	orig := filepath.Join(main, filepath.FromSlash(rel))
	if err := os.Rename(orig, kept); err != nil {
		return fmt.Errorf("keep untracked %s: %w", rel, err)
	}
	undo.kept = append(undo.kept, keptMove{orig: orig, kept: kept})
	return nil
}

// removeFile deletes rel under main and the directories it leaves empty, never main itself.
func removeFile(main, rel string) error {
	dest := filepath.Join(main, filepath.FromSlash(rel))
	if fi, err := os.Lstat(dest); err == nil && fi.IsDir() {
		return nil // a submodule checkout or untracked content: git leaves it, so do we
	}
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		return err
	}
	for dir := filepath.Dir(dest); dir != main && strings.HasPrefix(dir, main); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			break
		}
	}
	return nil
}

// writeMerges replaces each merged live file in place with its merged bytes, keeping its mode.
func writeMerges(main string, merges []liveMerge) error {
	for _, m := range merges {
		dest := filepath.Join(main, filepath.FromSlash(m.path))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := paths.AtomicWrite(dest, m.data, m.mode); err != nil {
			return fmt.Errorf("write merged %s: %w", m.path, err)
		}
	}
	return nil
}

// noteMerges records on res which landed paths were merged into live edits and which carry conflict markers.
func noteMerges(res *LandResult, merges []liveMerge) {
	for _, m := range merges {
		if m.conflict {
			res.Conflicted = append(res.Conflicted, m.path)
		} else {
			res.Merged = append(res.Merged, m.path)
		}
	}
}
