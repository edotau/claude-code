package worktree

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// staleAfter is the age threshold past which an entry's last-activity evidence marks it Stale.
const staleAfter = 14 * 24 * time.Hour

// Entry is one worktree; a failed inspection appends to Problems and leaves the fail-safe default (Dirty, not Merged).
type Entry struct {
	Path       string
	Branch     string
	Head       string
	Registered bool
	Exists     bool
	Locked     bool
	Dirty      bool
	Merged     bool
	Stale      bool
	Orphaned   bool
	// git itself reports stale administrative registration
	Prunable   bool
	ActivityAt time.Time
	// "reflog" | "index" | "filesystem" | "" (no evidence found)
	ActivitySource string
	// live refusal reason from in-use, lock or operation checks ("" = free)
	Busy     string
	Problems []string
	// commits the branch has that the merge target lacks, and the target has that it lacks
	Ahead, Behind int
	// other lanes (by name) and "main" (its uncommitted edits) mapped to the changed files shared with this lane
	Overlaps map[string][]string `json:",omitempty"`
	// dest's git-dir when the caller already resolved it
	gitDir string
	// Ancestry is known only for this List's matching porcelain and divergence snapshots.
	mergedKnown bool
	// Merged by patch-equivalence (cherry-picked), not ancestry: its branch needs `branch -D`.
	patchMerged bool
	// Merged by content: every file the lane's own commits touch is identical on target (count), else the differing ones.
	contentFiles int
	contentDiff  []string
	// land removes the worktree only: its branch is the one committed copy until `worktree clean`.
	keepBranch bool
}

// List returns every worktree under repo.Root (git registration plus directories on disk), each inspected.
func List(repo *Repo) ([]Entry, error) {
	registered, err := listPorcelain(repo)
	if err != nil {
		return nil, err
	}
	entries, err := unionFilesystem(repo, registered)
	if err != nil || len(entries) == 0 {
		return entries, err
	}
	// the process scan and the ref snapshot only read, so they overlap the branch lookup
	scan := startScan(entries)
	tips := startTips(repo.Main, entries)
	target, targetErr := currentBranch(repo.Main)
	if targetErr == nil {
		fillDivergenceWith(repo, entries, target, tips)
	}
	now := time.Now()
	in := scan()
	sem := make(chan struct{}, divergenceReads)
	var wg sync.WaitGroup
	for i := range entries {
		e := &entries[i]
		e.Orphaned = e.Registered != e.Exists
		if !e.Exists {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			problems := e.Problems
			e.Problems = nil
			if gd, err := gitDirFromPath(e.Path); err == nil {
				e.gitDir = gd
			}
			inspect(repo, e, target, targetErr, now)
			e.Problems = append(e.Problems, problems...)
			_, e.Busy = cleanBusyReason(e.Path, e.gitDir, in)
		})
	}
	wg.Wait()
	return entries, nil
}

// startScan starts the first process scan when some lane exists on disk; the result waits for it.
func startScan(entries []Entry) func() func(string) ([]Proc, error) {
	if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Exists }) {
		return func() func(string) ([]Proc, error) { return nil }
	}
	done := make(chan func(string) ([]Proc, error), 1)
	go func() { done <- firstLook() }()
	return func() func(string) ([]Proc, error) { return <-done }
}

// startTips snapshots the branch tips when readLanes will want them; the result waits for it.
func startTips(main string, entries []Entry) func() map[string]string {
	if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Exists && e.Branch != "" }) {
		return func() map[string]string { return nil }
	}
	done := make(chan map[string]string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		done <- branchTips(ctx, main)
	}()
	return func() map[string]string { return <-done }
}

// laneReads holds one lane's divergence git outputs.
type laneReads struct {
	counts, changed   []byte
	countErr, diffErr error
	head              string
}

// divergenceReads caps the concurrent git reads of one list.
const divergenceReads = 8

// fillDivergence sets Ahead/Behind per branch and Overlaps: files two lanes changed, or a lane and main's dirty edits.
func fillDivergence(repo *Repo, entries []Entry, target string) {
	fillDivergenceWith(repo, entries, target, nil)
}

// fillDivergenceWith is fillDivergence taking branch tips from tips (nil reads them here).
func fillDivergenceWith(repo *Repo, entries []Entry, target string, tips func() map[string]string) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	files := map[string]map[string]bool{}
	if tips == nil {
		tips = func() map[string]string { return branchTips(ctx, repo.Main) }
	}
	reads := readLanes(ctx, repo, entries, target, tips)
	if slices.ContainsFunc(reads, func(r laneReads) bool { return len(r.changed) > 0 }) {
		if out, err := gitCmd(ctx, "-C", repo.Main, "status", "--porcelain", "-z", "--untracked-files=no").Output(); err == nil {
			files["main"] = statusFiles(string(out))
		}
	}
	for i := range entries {
		e, r := &entries[i], &reads[i]
		if err := cmp.Or(r.countErr, r.diffErr); err != nil {
			e.Problems = append(e.Problems, divergenceProblem+err.Error())
			continue
		}
		fillCounts(e, r)
		if r.changed != nil {
			files[laneLabel(entries, e.Path)] = nameSet(textutil.SplitNUL(string(r.changed)))
		}
	}
	fillOverlaps(entries, files)
}

func fillOverlaps(entries []Entry, files map[string]map[string]bool) {
	for i := range entries {
		name := laneLabel(entries, entries[i].Path)
		for other, set := range files {
			if shared := sharedFiles(files[name], set); other != name && len(shared) > 0 {
				if entries[i].Overlaps == nil {
					entries[i].Overlaps = map[string][]string{}
				}
				entries[i].Overlaps[other] = shared
			}
		}
	}
}

func fillCounts(e *Entry, r *laneReads) {
	if r.counts == nil {
		return
	}
	if _, err := fmt.Sscanf(string(r.counts), "%d %d", &e.Behind, &e.Ahead); err != nil {
		e.Problems = append(e.Problems, divergenceProblem+err.Error())
		return
	}
	if e.Head != "" && e.Head == r.head {
		e.Merged, e.mergedKnown = e.Ahead == 0, true
	}
}

// divergenceProblem prefixes the Problem of a lane whose ahead/behind or changed files could not be read.
const divergenceProblem = "divergence unknown: "

// DivergenceUnknown reports whether this lane's +ahead -behind and overlaps could not be read.
func (e Entry) DivergenceUnknown() bool {
	return slices.ContainsFunc(e.Problems, func(p string) bool { return strings.HasPrefix(p, divergenceProblem) })
}

// readLanes runs every existing lane's two divergence reads concurrently, at most divergenceReads at once.
func readLanes(ctx context.Context, repo *Repo, entries []Entry, target string, tipsOf func() map[string]string) []laneReads {
	reads := make([]laneReads, len(entries))
	if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Exists && e.Branch != "" }) {
		return reads
	}
	tips := tipsOf()
	sem := make(chan struct{}, divergenceReads)
	var wg sync.WaitGroup
	run := func(dst *[]byte, err *error, args ...string) {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			*dst, *err = gitCmd(ctx, append([]string{"-C", repo.Main}, args...)...).Output()
		})
	}
	for i, e := range entries {
		if e.Exists && e.Branch != "" {
			left, right := target, e.Branch
			if tips[target] != "" && tips[e.Branch] != "" {
				left, right = tips[target], tips[e.Branch]
				reads[i].head = right
			}
			if left == right && reads[i].head != "" {
				reads[i].counts = []byte("0 0")
				continue
			}
			run(&reads[i].counts, &reads[i].countErr, "rev-list", "--left-right", "--count", left+"..."+right)
			run(&reads[i].changed, &reads[i].diffErr, "diff", "--name-only", "-z", left+"..."+right)
		}
	}
	wg.Wait()
	return reads
}

// branchTips is a snapshot for one divergence read; ambiguous names and failed reads use the original probes.
func branchTips(ctx context.Context, main string) map[string]string {
	out, err := gitCmd(ctx, "-C", main, "-c", "core.warnAmbiguousRefs=true", "for-each-ref",
		"--format=%(refname:short)%00%(objectname)%00%(objecttype)", "refs/heads/").Output()
	if err != nil {
		return nil
	}
	tips := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) == 3 && fields[2] == "commit" {
			tips[fields[0]] = fields[1]
		}
	}
	return tips
}

func laneLabel(entries []Entry, path string) string {
	name := filepath.Base(path)
	for _, e := range entries {
		if name == "main" || (e.Path != path && filepath.Base(e.Path) == name) {
			return path
		}
	}
	return name
}

// statusFiles reads the paths out of `git status --porcelain -z` (a rename record carries a second path).
func statusFiles(out string) map[string]bool {
	set := map[string]bool{}
	recs := strings.Split(out, "\x00")
	for i := 0; i < len(recs); i++ {
		if len(recs[i]) > 3 {
			set[recs[i][3:]] = true
			if strings.ContainsAny(recs[i][:2], "RC") && i+1 < len(recs) {
				i++
				set[recs[i]] = true
			}
		}
	}
	return set
}

func nameSet(names []string) map[string]bool {
	set := map[string]bool{}
	for _, n := range names {
		if n != "" {
			set[n] = true
		}
	}
	return set
}

// sharedFiles is the sorted intersection of two file sets.
func sharedFiles(a, b map[string]bool) []string {
	var shared []string
	for f := range a {
		if b[f] {
			shared = append(shared, f)
		}
	}
	slices.Sort(shared)
	return shared
}

// listPorcelain parses `git worktree list --porcelain -z`, keeping only records under repo.Root.
func listPorcelain(repo *Repo) ([]Entry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	out, err := gitCmd(ctx, "-C", repo.Main, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for _, rec := range splitRecords(string(out)) {
		e := parseRecord(rec)
		if e.Path == "" {
			continue
		}
		e.Path = paths.Canon(e.Path)
		if e.Path == repo.Main {
			continue
		}
		if !underRoots(repo, e.Path) {
			// registered elsewhere on disk, outside the convention this package governs
			continue
		}
		e.Registered = true
		entries = append(entries, e)
	}
	return entries, nil
}

// splitRecords breaks porcelain -z output into per-worktree blocks (a doubled NUL ends one).
func splitRecords(out string) []string {
	var recs []string
	for rec := range strings.SplitSeq(out, "\x00\x00") {
		if rec = strings.Trim(rec, "\x00"); rec != "" {
			recs = append(recs, rec)
		}
	}
	return recs
}

// parseRecord reads one porcelain record's NUL-separated "key value" lines.
func parseRecord(rec string) Entry {
	var e Entry
	for line := range strings.SplitSeq(rec, "\x00") {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			e.Path = val
		case "HEAD":
			e.Head = val
		case "branch":
			e.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "locked":
			e.Locked = true
		case "prunable":
			e.Prunable = true
		}
	}
	return e
}

// unionFilesystem adds an unregistered entry for each directory under repo.Root git did not list, and stats Exists.
func unionFilesystem(repo *Repo, registered []Entry) ([]Entry, error) {
	byPath := map[string]int{}
	for i, e := range registered {
		byPath[e.Path] = i
		_, err := os.Stat(e.Path)
		switch {
		case err == nil:
			registered[i].Exists = true
		case !os.IsNotExist(err):
			return nil, fmt.Errorf("stat registered worktree %s: %w", e.Path, err)
		}
	}
	for _, root := range repoRoots(repo) {
		dirs, err := worktreeDirNames(root)
		if err != nil {
			return nil, err
		}
		for _, name := range dirs {
			path := paths.Canon(filepath.Join(root, name))
			if _, ok := byPath[path]; ok {
				continue
			}
			registered = append(registered, Entry{Path: path, Exists: true})
		}
	}
	return registered, nil
}

// repoRoots lists the roots to scan: Root, then Legacy when set.
func repoRoots(repo *Repo) []string {
	if repo.Legacy == "" {
		return []string{repo.Root}
	}
	return []string{repo.Root, repo.Legacy}
}

// underRoots reports whether path sits at or below one of repo's roots.
func underRoots(repo *Repo, path string) bool {
	for _, root := range repoRoots(repo) {
		if rel, err := filepath.Rel(paths.Canon(root), path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// inspect fills Dirty, Merged, Stale and activity on e; a failed git call goes to Problems with the fail-safe default.
func inspect(repo *Repo, e *Entry, target string, targetErr error, now time.Time) {
	e.Dirty = true
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	// the status probe and the merge checks only read, so they overlap; the dirty problem still lists first
	var dirty bool
	var dirtyErr error
	var wg sync.WaitGroup
	wg.Go(func() { dirty, dirtyErr = isDirty(ctx, e.Path) })
	defer func() {
		wg.Wait()
		if dirtyErr != nil {
			e.Problems = append([]string{"dirty check failed: " + dirtyErr.Error()}, e.Problems...)
		} else {
			e.Dirty = dirty
		}
		e.Stale = !e.ActivityAt.IsZero() && now.Sub(e.ActivityAt) > staleAfter
	}()

	switch {
	case targetErr != nil:
		e.Problems = append(e.Problems, "merge target unresolved: "+targetErr.Error())
	case e.Head == "":
		e.Problems = append(e.Problems, "worktree HEAD unknown")
	case e.mergedKnown:
		e.markPatchMerged(ctx, repo.Main, target)
	default:
		merged, runErr := isAncestor(ctx, repo.Main, e.Head, target)
		e.Merged = merged
		if runErr != nil {
			e.Problems = append(e.Problems, "merge check failed: "+runErr.Error())
		} else {
			e.markPatchMerged(ctx, repo.Main, target)
		}
	}

	e.markLedgerMerged(repo.Main)

	gitDir, gdErr := e.gitDir, error(nil)
	if gitDir == "" {
		gitDir, gdErr = gitDirFromPath(e.Path)
	}
	if gdErr != nil {
		e.Problems = append(e.Problems, "git-dir lookup failed: "+gdErr.Error())
	} else {
		e.ActivityAt, e.ActivitySource = activity(gitDir, e.Path)
	}
}

// markLedgerMerged sets Merged when the ledger shows this very head collapsed or landed; later target commits keep it.
func (e *Entry) markLedgerMerged(main string) {
	e.Merged = e.Merged || ledgerRecordsHead(main, filepath.Base(e.Path), e.Head)
}

// markPatchMerged sets Merged when every commit e.Head has over target already sits on target as a patch.
func (e *Entry) markPatchMerged(ctx context.Context, main, target string) {
	if e.Merged {
		return
	}
	out, err := gitCmd(ctx, "-C", main, "cherry", target, e.Head).Output()
	if err != nil {
		e.Problems = append(e.Problems, "merge check failed: "+err.Error())
		return
	}
	rows := strings.Split(strings.TrimSpace(string(out)), "\n")
	if rows[0] == "" {
		return
	}
	var own []string
	for _, row := range rows {
		if sha, ok := strings.CutPrefix(row, "+ "); ok {
			own = append(own, sha)
		}
	}
	if len(own) > 0 {
		e.markContentMerged(ctx, main, target, own)
		return
	}
	e.Merged, e.patchMerged = true, true
}

// markContentMerged sets Merged when every file the own commits touch is identical on target and e.Head.
func (e *Entry) markContentMerged(ctx context.Context, main, target string, own []string) {
	var files []string
	seen := map[string]bool{}
	for _, sha := range own {
		names, err := gitNames(ctx, main, "diff-tree", "-z", "--no-commit-id", "--name-only", "-r", "--root", sha)
		if err != nil {
			e.Problems = append(e.Problems, "merge check failed: "+err.Error())
			return
		}
		for _, f := range names {
			if !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
	}
	if len(files) == 0 {
		return
	}
	args := append([]string{"--literal-pathspecs", "diff", "-z", "--name-only", target, e.Head, "--"}, files...)
	diff, err := gitNames(ctx, main, args...)
	if err != nil {
		e.Problems = append(e.Problems, "merge check failed: "+err.Error())
		return
	}
	if e.contentDiff = diff; len(diff) == 0 {
		e.Merged, e.patchMerged, e.contentFiles = true, true, len(files)
	}
}

// gitNames runs git in main and returns its NUL-separated, non-empty output fields.
func gitNames(ctx context.Context, main string, args ...string) ([]string, error) {
	out, err := gitCmd(ctx, append([]string{"-C", main}, args...)...).Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f != "" {
			names = append(names, f)
		}
	}
	return names, nil
}

// gitDirFromPath resolves a worktree's git-dir from <path>/.git: a directory, or a linked worktree's gitdir file.
func gitDirFromPath(path string) (string, error) {
	dotGit := filepath.Join(path, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return dotGit, nil
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return "", err
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s: no gitdir: line", dotGit)
	}
	dir := strings.TrimSpace(rest)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	return dir, nil
}

// activity picks the newer of the reflog and index as last-use evidence, else the directory mtime (named in source).
func activity(gitDir, worktreePath string) (time.Time, string) {
	var best time.Time
	source := ""
	for _, c := range []struct{ file, name string }{{"logs/HEAD", "reflog"}, {"index", "index"}} {
		if fi, err := os.Stat(filepath.Join(gitDir, filepath.FromSlash(c.file))); err == nil && fi.ModTime().After(best) {
			best, source = fi.ModTime(), c.name
		}
	}
	if source != "" {
		return best, source
	}
	if fi, err := os.Stat(worktreePath); err == nil {
		return fi.ModTime(), "filesystem"
	}
	return time.Time{}, ""
}

// probeTimeout bounds each read-only git/lsof/ps probe so a hung filesystem cannot block List, inspect or Clean.
var probeTimeout = 30 * time.Second

// tagShares reports whether a tag may share the branch name (--short would disambiguate); unknown counts as yes.
func tagShares(main, branch string) bool {
	gitDir, err := gitDirFromPath(main)
	if err != nil {
		return true
	}
	exists, known := refExists(commonDirOf(gitDir), "refs/tags/"+branch)
	return exists || !known
}

// currentBranch is main's checked-out branch (the merge target); detached HEAD uses the OID.
func currentBranch(main string) (string, error) {
	if ref, sha, ok := readHEAD(main); ok {
		if branch, isBranch := strings.CutPrefix(ref, "refs/heads/"); isBranch && !tagShares(main, branch) {
			return branch, nil
		} else if sha != "" {
			return sha, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	if out, err := gitCmd(ctx, "-C", main, "symbolic-ref", "--short", "-q", "HEAD").Output(); err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	out, err := gitCmd(ctx, "-C", main, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// asExitErr extracts a process exit code, so callers tell git's clean exit 1 ("no") from a real failure.
func asExitErr(err error) (int, bool) {
	type exitCoder interface{ ExitCode() int }
	if ee, ok := err.(exitCoder); ok {
		return ee.ExitCode(), true
	}
	return 0, false
}

// EligibleForClean mirrors the bar Clean rechecks live (cleanBusyReason, cleanInspectReason); list never acts.
func (e Entry) EligibleForClean() bool {
	return e.Exists && !e.Orphaned && !e.Locked && !e.Dirty && e.Merged && e.Busy == "" && len(e.Problems) == 0
}

// StatusFlags lists the entry's state words for the text list; "clean" when none apply.
func (e Entry) StatusFlags() []string {
	var status []string
	if e.Dirty {
		status = append(status, "dirty")
	}
	if e.Merged {
		status = append(status, "merged")
	}
	if e.Stale {
		status = append(status, fmt.Sprintf("stale(%s)", e.ActivitySource))
	}
	if e.Orphaned {
		status = append(status, "orphaned")
	}
	if e.Prunable {
		status = append(status, "prunable")
	}
	if e.Locked {
		status = append(status, "locked")
	}
	if len(status) == 0 {
		status = append(status, "clean")
	}
	return status
}

// worktreeDirNames lists the directory names directly under root; a missing root is an empty list.
func worktreeDirNames(root string) ([]string, error) {
	ents, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// Names lists the worktree dirs under cwd's repo root (~/worktrees/<repo>) — a plain listing, fast for Tab.
func Names(cwd string) []string {
	repo, err := ResolveRepo(cwd)
	if err != nil {
		return nil
	}
	var names []string
	for _, root := range repoRoots(repo) {
		n, _ := worktreeDirNames(root)
		names = append(names, n...)
	}
	return names
}
