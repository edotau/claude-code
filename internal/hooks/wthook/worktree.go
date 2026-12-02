package wthook

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Create replaces `.claude/worktrees/<name>` with <root>/<repo>/<name>, printing the path; it fails CLOSED.
func Create(in *core.Input) core.Result {
	if res, ok := createV2(in); ok {
		return res
	}
	return createV1(in)
}

func createV1(in *core.Input) core.Result {
	var stderr bytes.Buffer
	// The live payload carries only `name`; the documented worktree_path/branch are honored if they ever appear.
	name := in.Nested("name")
	if name == "" {
		name = filepath.Base(filepath.Clean(in.Nested("worktree_path")))
	}
	repo, err := worktree.ResolveRepo(in.CWD)
	if top, _ := paths.CheckoutOf(in.CWD); err != nil && top == "" { // no repo at cwd: a harness lane
		repo, err = worktree.ResolveRepo(paths.ConfigDir())
	}
	if err != nil {
		fmt.Fprintf(&stderr, "worktree-create: %v\n", err)
		return core.ExitResult(1, stderr.String())
	}
	ctx, cancel := core.HookContext("worktree-create")
	defer cancel()
	deadline, _ := ctx.Deadline()
	var mu sync.Mutex
	legs := map[string]time.Duration{}
	opt := worktree.CreateOptions{
		Branch: in.Nested("branch"), Session: in.SessionID, Log: &stderr, Deadline: deadline,
		Mark: func(leg string, start time.Time) {
			mu.Lock()
			defer mu.Unlock()
			legs[leg] += time.Since(start)
		},
	}
	dest, err := worktree.Create(repo, name, opt)
	for try := 0; try < 3 && err != nil && (strings.Contains(err.Error(), "basename collision") ||
		strings.Contains(err.Error(), "another create is still running")); try++ { // R38: an overlap takes a unique name, never an error
		fmt.Fprintf(&stderr, "worktree-create: %v; taking a unique name\n", err)
		name, opt.Branch = name+"-"+strings.ToLower(rand.Text()[:6]), ""
		dest, err = worktree.Create(repo, name, opt)
	}
	if err != nil {
		fmt.Fprintf(&stderr, "worktree-create: %v\n", err)
		return core.ExitResult(1, stderr.String())
	}
	res := core.ExitResult(core.ExitProceed, stderr.String())
	res.Stdout = strings.TrimSpace(dest)
	res.Legs = legs
	return res
}

// Remove removes a hook-created worktree; no --force, so a dirty tree stays and the removal reports failure.
func Remove(in *core.Input, stderr io.Writer) int {
	path := in.Nested("worktree_path")
	if path == "" {
		fmt.Fprintln(stderr, "worktree-remove: payload has no worktree_path")
		return 1
	}
	if code, ok := removeV2(in, path, stderr); ok {
		return code
	}
	return removeV1(path, stderr)
}

func removeV1(path string, stderr io.Writer) int {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "worktree-remove: %s is already gone\n", path) // a stale registration is left to worktree clean
		return core.ExitProceed
	}
	if reason, err := worktree.InUseBy(path); err != nil {
		fmt.Fprintf(stderr, "worktree-remove: in-use check failed: %v\n", err)
		return 1
	} else if reason != "" {
		fmt.Fprintf(stderr, "worktree-remove: %s\n", reason)
		return 1
	}
	ctx, cancel := core.HookContext("worktree-remove")
	defer cancel()
	main := paths.MainCheckout(path)
	branch, err := proc.RunGit(ctx, path, "branch", "--show-current")
	if err != nil {
		fmt.Fprintf(stderr, "worktree-remove: warning: branch probe failed, its branch is kept: %v\n", err)
	}
	head, err := proc.RunGit(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		fmt.Fprintf(stderr, "worktree-remove: warning: HEAD probe failed, the ledger records no head: %v\n", err)
	}
	if _, err := proc.RunGit(ctx, main, "worktree", "remove", path); err != nil {
		fmt.Fprintf(stderr, "worktree-remove: %v\n", err)
		return 1
	}
	branchDeleted := false
	if b := strings.TrimSpace(branch); b != "" {
		_, derr := proc.RunGit(ctx, main, "branch", "-d", b)
		branchDeleted = derr == nil
	}
	if err := worktree.CloseLedger(main, filepath.Base(filepath.Clean(path)), worktree.LedgerClose{
		Via: "remove", Head: strings.TrimSpace(head), BranchDeleted: branchDeleted,
	}); err != nil {
		fmt.Fprintf(stderr, "worktree-remove: warning: ledger: %v\n", err)
	}
	return core.ExitProceed
}

// worktreeModeEnv is the vault's worktree mode; only `lanes` changes this hook package's behaviour.
const worktreeModeEnv = "WORKTREE_MODE"

// worktreeLanes is lanes mode: nothing tracked is edited in the live checkout, work goes to a lane.
func worktreeLanes() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(worktreeModeEnv)), "lanes")
}

// Busy runs on UserPromptSubmit: the busy line when the peer set changed (mode on), then drained notices.
func Busy(in *core.Input) core.Result {
	ctx, cancel := core.HookContext("worktree-busy")
	defer cancel()
	run := newRun(ctx, in)
	busyWarn := ""
	if err := notePrompt(ctx, in); err != nil { // before the notices, so this prompt counts the owner present
		busyWarn = fmt.Sprintf("worktree-busy: WARNING — %v", err)
	}
	notes, warn := noticeContext(ctx, in, run)
	asks, askErr := openAsks(ctx, in)
	busyWarn = core.JoinContext(busyWarn, askErr)
	audits := strings.Join(worktree.AuditReports(), "\n")
	// notes lead with fix-now directives, already recorded as delivered, so unbounded peer and audit text goes after
	return core.Result{Context: core.JoinContext(notes, audits, asks), Stderr: core.JoinContext(busyWarn, warn)}
}

// openAskLines caps the OPEN ASKS block, header included.
const openAskLines = 8

// openAsks ledgers a main session's typed prompt, then lists its earlier open asks; warn is the warning, if any.
func openAsks(ctx context.Context, in *core.Input) (block, warn string) {
	if !mainSession(ctx, in) {
		return "", ""
	}
	p, id := strings.TrimSpace(in.Prompt), ""
	if p != "" && !core.AutomatedDelivery(p) && !strings.HasPrefix(p, "[SYSTEM NOTIFICATION") && !strings.HasPrefix(p, "<task-notification") {
		var err error
		if id, err = worktree.NoteAsk(in.SessionID, p); err != nil {
			warn = fmt.Sprintf("worktree-busy: WARNING — ask ledger: %v", err)
		}
	}
	block, err := worktree.AsksContext(in.SessionID, id, openAskLines)
	if err != nil {
		warn = core.JoinContext(warn, fmt.Sprintf("worktree-busy: WARNING — ask ledger: %v", err))
	}
	return block, warn
}

// checkoutInfo is CheckoutPeersInfo's result.
type checkoutInfo struct {
	top, branch string
	nested      []string
}

// hookRun memoizes checkout and peer discovery for the payload's directory (cwd, else the process's).
type hookRun struct {
	dir      string
	checkout func() checkoutInfo
	peers    func() ([]worktree.Proc, error)
}

func newRun(ctx context.Context, in *core.Input) *hookRun {
	r := &hookRun{dir: in.CWD}
	if r.dir == "" {
		r.dir, _ = os.Getwd()
	}
	r.checkout = sync.OnceValue(func() checkoutInfo {
		top, branch, nested := worktree.CheckoutPeersInfo(ctx, r.dir)
		return checkoutInfo{top, branch, nested}
	})
	r.peers = sync.OnceValues(func() ([]worktree.Proc, error) {
		c := r.checkout()
		return worktree.PeersOf(ctx, c.top, c.nested)
	})
	return r
}

// busyScanTTL is how long the state file's mtime vouches for the last peer scan (about 300 ms of git and lsof).
var busyScanTTL = time.Minute

// gitAnyCmd pre-screens a Bash command for any git invocation: the moment a drained notice matters most.
var gitAnyCmd = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\bgit\b`) })

// failureLines caps the failure lines per prompt (about 1.2 KB), apart from the 4000-byte inbox drains.
const (
	failureLines = 3
	failureFetch = 500 // the log keeps 500 records; filter by repo before the cap
	failureCols  = 80
	failureWait  = 200 * time.Millisecond
)

// repoFailures keeps the records of the session's main checkout and those carrying no repo.
func repoFailures(fails []worktree.Failure, top string) []worktree.Failure {
	if len(fails) == 0 {
		return nil
	}
	want := realDir(top)
	real := map[string]string{top: want, want: want}
	return slices.DeleteFunc(slices.Clone(fails), func(f worktree.Failure) bool {
		if f.Repo == "" {
			return false
		}
		r, ok := real[f.Repo]
		if !ok {
			r = realDir(f.Repo)
			real[f.Repo] = r
		}
		return r != want
	})
}

func realDir(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// failureNotice renders f as one line within failureCols; open is true while nobody holds or finished it.
func failureNotice(f worktree.Failure) (line string, open bool) {
	holder, done := worktree.FailureHolder(worktree.FailuresDir(), f.ID)
	kind, holder := string(f.Kind), textutil.CapRunes(holder, 16, "…")
	room := failureCols - len("failure  ") - len(kind) - 1 // the ellipsis
	if holder != "" {
		room -= len(assets.HookFailureLine("", "", holder)) - len("failure  ")
	}
	body := textutil.CapRunes(strings.Join(strings.Fields(f.Subject+": "+f.Summary), " "), max(room, 8), "…")
	return assets.HookFailureLine(kind, body, holder), holder == "" && !done
}

// inboxLines is this session's drained notices plus the divergence line, and the warning an infra error earns.
func inboxLines(ctx context.Context, in *core.Input, run *hookRun) (lines []string, warn string) {
	notices, drainErr := worktree.DrainFor(in.SessionID, func() string { return run.checkout().top })
	for _, n := range notices {
		who := n.Kind + ", from " + n.From
		if n.Kind == n.From {
			who = n.Kind
		}
		lines = append(lines, assets.HookNoticeLine(who, n.Text))
	}
	if drainErr != nil {
		warn += assets.HookNoticeDrainWarn(drainErr.Error())
	}
	line, err := divergedLine(ctx, in, run)
	if err != nil {
		warn = strings.TrimSpace(warn + assets.HookNoticeDivergeWarn(err.Error()))
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines, warn
}

// noticeContext drains this session's inbox and adds the divergence line; warn names an infra error (fail open).
func noticeContext(ctx context.Context, in *core.Input, run *hookRun) (text, warn string) {
	fails, more, failErr := worktree.FailuresSinceWithin(worktree.FailuresDir(), in.SessionID, failureFetch, failureWait)
	if errors.Is(failErr, paths.ErrLockTimeout) { // busy log: stay silent, the cursor did not move
		failErr = nil
	}
	tail, warn := inboxLines(ctx, in, run) // the slow reads run first: a directive is recorded only just before the return
	main := mainSession(ctx, in)
	var lines []string
	var sent map[string]bool
	if len(fails) > 0 || main {
		_, mainRepo := paths.CheckoutOf(run.dir)
		var fixErr error
		lines, sent, fixErr = fixNowLines(ctx, in, mainRepo, true)
		failErr = cmp.Or(failErr, fixErr)
		fails = slices.DeleteFunc(repoFailures(fails, mainRepo), func(f worktree.Failure) bool { return fixNowHides(ctx, main, sent, f) })
	}
	lines = appendFailureLines(lines, fails, more)
	if failErr != nil {
		warn += assets.HookFailuresWarn(failErr.Error())
	}
	lines = append(lines, tail...)
	return core.CapContext(strings.Join(lines, "\n")), warn
}

func appendFailureLines(lines []string, fails []worktree.Failure, more int) []string {
	if len(fails) > failureLines {
		more, fails = more+len(fails)-failureLines, fails[:failureLines]
	}
	claim := ""
	for _, f := range fails {
		line, open := failureNotice(f)
		lines = append(lines, line)
		if open && claim == "" {
			claim = assets.HookFailureClaim(f.ID)
		}
	}
	if more > 0 {
		lines = append(lines, assets.HookFailuresMore(more))
	}
	if claim != "" {
		lines = append(lines, claim)
	}
	return lines
}

// divergence is a checkout whose HEAD and upstream both have commits the other lacks.
type divergence struct {
	head, up, branch, upName string
	ahead, behind            int
	rewritten                bool // some commit's patch sits on both sides
}

// divergedLine returns the line the last background scan left for this session, and starts the next scan when due.
func divergedLine(_ context.Context, in *core.Input, run *hookRun) (string, error) {
	file := divergedLineFile(in.SessionID)
	// Rename first so a result published meanwhile lands in a fresh file instead of being deleted unread.
	var raw []byte
	if _, err := os.Lstat(file); err == nil { // warm path: nothing waiting, skip the rename dance
		taken := fmt.Sprintf("%s.%d.%d", file, os.Getpid(), time.Now().UnixNano())
		if os.Rename(file, taken) == nil {
			raw, _ = os.ReadFile(taken)
			_ = os.Remove(taken)
		}
	}
	line := ""
	var rec struct{ Top, Key, Text string }
	if len(raw) > 0 && json.Unmarshal(raw, &rec) == nil && rec.Top == run.checkout().top {
		// Stale-while-revalidate: a result waits for the next prompt; the worker deletes it once divergence clears.
		if line = strings.TrimSpace(rec.Text); line != "" && !firstSighting(in.SessionID, rec.Key) {
			line = "" // an overlapping worker republished a pair already delivered
		}
	}
	if divergedCheckDue(in.SessionID) && !busySpawn(in.SessionID, run.dir) {
		return line, errors.New("divergence scan did not start")
	}
	return line, nil
}

// divergedLineFile is where the worker leaves the session's line (empty when none).
func divergedLineFile(session string) string {
	return filepath.Join(paths.StateDir(), "worktree-diverged", worktree.SessionSlug(session)+".line")
}

// scanDiverged names a shared checkout's divergence once per (HEAD, upstream) pair; returns line and seen key.
func scanDiverged(ctx context.Context, in *core.Input, run *hookRun) (string, string, error) {
	d, err := divergedAt(ctx, run.dir)
	if d == nil || err != nil {
		return "", "", err
	}
	top := run.checkout().top
	if top == "" {
		return "", "", nil
	}
	if top != paths.Real(paths.ConfigDir()) {
		peers, err := run.peers()
		if len(peers) == 0 || err != nil {
			return "", "", err
		}
	}
	key := "diverged\t" + d.head + "\t" + d.up
	if seen, err := core.SeenHas(seenKind, in.SessionID, key); err == nil && seen {
		return "", "", nil
	}
	return assets.HookDiverged(d.branch, d.upName, d.ahead, d.behind, d.rewritten), key, nil
}

// busyRefreshArg starts the detached divergence scan: `<session> <cwd>`.
const busyRefreshArg = "--internal-worktree-busy"

// busySpawn is the detached-start seam, logging to state/harness/worktree/busy.log.
var busySpawn = func(session, dir string) bool { return spawnLogged("busy.log", busyRefreshArg, session, dir) }

// runBusyRefresh scans for divergence (10 s) and stores the line for the session's next prompt.
func runBusyRefresh(session, dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in := &core.Input{SessionID: session, CWD: dir}
	run := newRun(ctx, in)
	line, key, err := scanDiverged(ctx, in, run)
	file := divergedLineFile(session)
	if ctx.Err() != nil {
		line, key, err = "worktree-busy: divergence scan timed out after 10s; retried next prompt", "busy-timeout\t"+time.Now().Format(time.RFC3339Nano), nil
	}
	if err != nil {
		fmt.Println("worktree-busy: " + err.Error())
		return
	}
	if line == "" {
		_ = os.Remove(file) // divergence cleared or already seen: drop any undelivered result
		return
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		fmt.Println("worktree-busy: " + err.Error())
		return
	}
	payload, err := json.Marshal(struct{ Top, Key, Text string }{run.checkout().top, key, line})
	if err != nil {
		fmt.Println("worktree-busy: " + err.Error())
		return
	}
	if err := paths.AtomicWriteNoSync(file, payload, 0o600); err != nil {
		fmt.Println("worktree-busy: " + err.Error())
		return
	}
}

// divergedCheckDue rate-limits the divergence git call to once per busyScanTTL per session, via an empty stamp file.
func divergedCheckDue(session string) bool {
	stamp := filepath.Join(paths.StateDir(), "worktree-diverged", worktree.SessionSlug(session))
	st, err := os.Stat(stamp)
	if err == nil && time.Since(st.ModTime()) < busyScanTTL {
		return false
	}
	if os.MkdirAll(filepath.Dir(stamp), 0o700) == nil {
		if err != nil {
			core.PruneSeen(filepath.Dir(stamp))
		}
		_ = os.WriteFile(stamp, nil, 0o600)
	}
	return true
}

type divergenceMemo struct {
	key   string
	value *divergence
}

var divergenceCache = struct {
	sync.Mutex
	byDir map[string]divergenceMemo
}{byDir: make(map[string]divergenceMemo)}

// divergenceKey includes ref names because equal commits can belong to differently named tracking branches.
func divergenceKey(dir string) (string, bool) {
	key, branch, up, _, ok := namedRefPair(dir)
	return key + "\t" + branch + "\t" + up, ok
}

// divergedAt reuses the full result only while refs, tracking names and ancestry safety checks hold.
func divergedAt(ctx context.Context, dir string) (*divergence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, keyed := divergenceKey(dir)
	if keyed {
		divergenceCache.Lock()
		memo, found := divergenceCache.byDir[dir]
		divergenceCache.Unlock()
		if found && memo.key == key {
			return cloneDivergence(memo.value), nil
		}
	}
	d, err := readDivergence(ctx, dir)
	if again, ok := divergenceKey(dir); keyed && ok && again == key && err == nil {
		divergenceCache.Lock()
		if len(divergenceCache.byDir) >= 128 {
			clear(divergenceCache.byDir)
		}
		divergenceCache.byDir[dir] = divergenceMemo{key, cloneDivergence(d)}
		divergenceCache.Unlock()
	}
	return d, err
}

func cloneDivergence(d *divergence) *divergence {
	if d == nil {
		return nil
	}
	copy := *d
	return &copy
}

// readDivergence reads dir's ahead/behind counts against its upstream; nil when there is no upstream or no divergence.
func readDivergence(ctx context.Context, dir string) (*divergence, error) {
	a, b, err := aheadBehind(ctx, dir)
	if err != nil || a == 0 || b == 0 {
		return nil, err
	}
	top, d, ok := refNames(dir)
	if !ok { // git shortens a name differently when another ref shares it
		ids, _, err := proc.Git(ctx, dir, "rev-parse", "--show-toplevel", "HEAD", "@{upstream}", "--abbrev-ref", "HEAD",
			"@{upstream}")
		if len(ids) != 5 {
			return nil, err
		}
		top, d = ids[0], &divergence{head: ids[1], up: ids[2], branch: ids[3], upName: ids[4]}
	}
	d.ahead, d.behind = a, b
	d.rewritten, err = rewrittenAt(ctx, dir, top, a, b)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// refNames is dir's checkout root and HEAD and upstream names from the ref files; ok=false when git must name them.
func refNames(dir string) (top string, d *divergence, ok bool) {
	key, branch, upRef, common, ok := namedRefPair(dir)
	if !ok {
		return "", nil, false
	}
	upName, isRef := shortRef(upRef)
	if !isRef || ambiguousRef(common, "refs/heads/"+branch, branch) || ambiguousRef(common, upRef, upName) {
		return "", nil, false
	}
	ids := strings.Split(key, "\t") // top, HEAD sha, upstream sha
	return ids[0], &divergence{head: ids[1], up: ids[2], branch: branch, upName: upName}, true
}

// shortRef is ref's name as git abbreviates a branch or remote-tracking ref.
func shortRef(ref string) (string, bool) {
	for _, prefix := range []string{"refs/heads/", "refs/remotes/"} {
		if short, ok := strings.CutPrefix(ref, prefix); ok {
			return short, true
		}
	}
	return "", false
}

// ambiguousRef reports whether another ref answers to short, so git would print more than short for full.
func ambiguousRef(common, full, short string) bool {
	packed, _ := os.ReadFile(filepath.Join(common, "packed-refs"))
	for _, cand := range []string{short, "refs/" + short, "refs/tags/" + short, "refs/heads/" + short,
		"refs/remotes/" + short, "refs/remotes/" + short + "/HEAD"} {
		if cand == full {
			continue
		}
		_, err := os.Lstat(filepath.Join(common, cand)) // a path under a file (ENOTDIR) cannot be a ref
		absent := os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR)
		if !absent || strings.Contains(string(packed), " "+cand+"\n") {
			return true
		}
	}
	return false
}

// rewrittenAt reports whether a commit's patch sits on both sides; the flag is cached with the counts.
func rewrittenAt(ctx context.Context, dir, top string, ahead, behind int) (bool, error) {
	key, keyed := refPair(dir)
	cache := revsFile(key)
	if keyed {
		if _, flag, ok := cachedRevs(cache, key); ok && flag != "" {
			return flag == "1", nil
		}
	}
	// A rewrite (amend, rebase) leaves the same patch on both sides; --cherry-mark tags those commits "=".
	marked, _, err := proc.Git(ctx, dir, "rev-list", "--left-right", "--cherry-mark", "HEAD...@{upstream}")
	if err != nil {
		return false, err
	}
	rewritten := slices.ContainsFunc(marked, func(l string) bool { return strings.HasPrefix(l, "=") && hasPatch(ctx, top, l[1:]) })
	// Refs that moved while rev-list ran may not match its output, so only an unchanged key is stored.
	if again, _ := refPair(dir); keyed && again == key && os.MkdirAll(filepath.Dir(cache), 0o700) == nil {
		flag := map[bool]string{true: "1", false: "0"}[rewritten]
		_ = paths.AtomicWriteNoSync(cache, []byte(key+"\n"+fmt.Sprintf("%d\t%d", ahead, behind)+"\n"+flag), 0o600)
	}
	return rewritten, nil
}

// hasPatch reports whether commit changes a file; empty commits share one patch-id yet replace nothing.
func hasPatch(ctx context.Context, dir, commit string) bool {
	files, _, err := proc.Git(ctx, dir, "diff-tree", "--root", "-r", "--name-only", "--no-commit-id", commit)
	return err != nil || len(files) > 0 && files[0] != ""
}

// bothSides parses rev-list --left-right --count output; ok=false for anything else.
func bothSides(line string) (ahead, behind int, ok bool) {
	f := strings.Fields(line)
	if len(f) != 2 {
		return 0, 0, false
	}
	ahead, aerr := strconv.Atoi(f[0])
	behind, berr := strconv.Atoi(f[1])
	return ahead, behind, aerr == nil && berr == nil
}

// aheadBehind is rev-list's HEAD...@{upstream} counts, reused while the HEAD and upstream ref shas stay unchanged.
func aheadBehind(ctx context.Context, dir string) (ahead, behind int, err error) {
	key, keyed := refPair(dir)
	cache := revsFile(key)
	if keyed {
		if counts, _, ok := cachedRevs(cache, key); ok {
			if ahead, behind, ok := bothSides(counts); ok {
				return ahead, behind, nil
			}
		}
	}
	counts, ok, err := proc.Git(ctx, dir, "rev-list", "--left-right", "--count", "HEAD...@{upstream}")
	if err != nil || !ok {
		return 0, 0, err // !ok: not a repo, detached, or no upstream
	}
	ahead, behind, _ = bothSides(counts[0])
	// Refs that moved while rev-list ran may not match its counts, so only an unchanged key is stored.
	if again, _ := refPair(dir); keyed && again == key && os.MkdirAll(filepath.Dir(cache), 0o700) == nil {
		_ = paths.AtomicWriteNoSync(cache, []byte(key+"\n"+counts[0]), 0o600) // a lost cache only costs the next spawn
	}
	return ahead, behind, nil
}

func revsFile(key string) string {
	return filepath.Join(paths.StateDir(), "worktree-diverged", "revs-"+textutil.SHA256Hex([]byte(key))[:16])
}

// cachedRevs reads the counts line stored under key and its rewrite flag ("1", "0", or "" when not computed yet).
func cachedRevs(cache, key string) (counts, flag string, ok bool) {
	raw, err := os.ReadFile(cache)
	k, rest, cut := strings.Cut(string(raw), "\n")
	if err != nil || !cut || k != key {
		return "", "", false
	}
	counts, flag, _ = strings.Cut(rest, "\n")
	return counts, flag, true
}

// refPair is "<checkout>\t<HEAD sha>\t<upstream sha>" read from the ref files; ok=false leaves it to git.
func refPair(dir string) (string, bool) {
	key, _, _, _, ok := namedRefPair(dir)
	return key, ok
}

func namedRefPair(dir string) (key, branchName, upstream, common string, ok bool) {
	top, gitDir, common, ok := keyableCheckout(dir)
	if !ok {
		return "", "", "", "", false
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	ref, symbolic := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref: ")
	branch, isBranch := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !symbolic || !isBranch {
		return "", "", "", "", false
	}
	upRef, ok := upstreamRef(common, branch)
	head, headOK := refSha(common, ref)
	up, upOK := refSha(common, upRef)
	if !ok || !headOK || !upOK {
		return "", "", "", "", false
	}
	return top + "\t" + head + "\t" + up, branch, upRef, common, true
}

// keyableCheckout finds dir's checkout as git would; ok=false when env or repo state makes file-read counts unsafe.
func keyableCheckout(dir string) (top, gitDir, common string, ok bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return "", "", "", false
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // git resolves cwd before its walk, so a lexical walk could find another repo
	}
	top, _ = paths.CheckoutOf(dir)
	if gitDir, ok = gitDirOf(top); !ok {
		return "", "", "", false
	}
	common = commonDirOf(gitDir)
	return top, gitDir, common, stableAncestry(gitDir, common)
}

// gitDirOf is top's .git directory, following a linked worktree's "gitdir:" file.
func gitDirOf(top string) (string, bool) {
	if top == "" {
		return "", false
	}
	dotGit := filepath.Join(top, ".git")
	st, err := os.Stat(dotGit)
	if err != nil || st.IsDir() {
		return dotGit, err == nil
	}
	raw, err := os.ReadFile(dotGit)
	ptr, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
	if err != nil || !ok || ptr == "" {
		return "", false
	}
	if !filepath.IsAbs(ptr) {
		ptr = filepath.Join(top, ptr)
	}
	return ptr, true
}

// stableAncestry is false when shallow, grafts, replace refs or per-worktree/global branch config can change counts.
func stableAncestry(gitDir, common string) bool {
	for _, p := range []string{filepath.Join(common, "shallow"), filepath.Join(common, "info", "grafts"),
		filepath.Join(gitDir, "config.worktree")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			return false
		}
	}
	if names, err := os.ReadDir(filepath.Join(common, "refs", "replace")); len(names) > 0 || err != nil && !os.IsNotExist(err) {
		return false
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil && !os.IsNotExist(err) || strings.Contains(string(packed), " refs/replace/") {
		return false
	}
	return !globalBranchConfig()
}

// globalBranchConfig rejects external tracking overrides; proc.RunGit scrubs GIT_CONFIG_* environment overrides.
func globalBranchConfig() bool {
	home, _ := os.UserHomeDir()
	xdg := cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	files := []string{filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config"),
		"/etc/gitconfig", "/usr/local/etc/gitconfig", "/opt/homebrew/etc/gitconfig"}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil && !os.IsNotExist(err) {
			return true
		}
		for line := range strings.Lines(string(raw)) {
			line = strings.ToLower(strings.TrimSpace(line))
			for _, prefix := range []string{"[branch", "[remote", "[include", "[extensions"} {
				if strings.HasPrefix(line, prefix) {
					return true
				}
			}
		}
	}
	return false
}

// commonDirOf is where a linked worktree's gitdir keeps shared refs and config (its commondir file), else gitDir.
func commonDirOf(gitDir string) string {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	common := strings.TrimSpace(string(raw))
	if filepath.IsAbs(common) {
		return common
	}
	return filepath.Join(gitDir, common)
}

// upstreamRef is branch's upstream ref from the repo config; ok=false unless the remote has the one default refspec.
func upstreamRef(common, branch string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return "", false
	}
	cfg, ok := sectionConfig(string(raw), `[branch "`+branch+`"]`)
	ext, _ := sectionConfig(string(raw), "[extensions]")
	merge, remote := only(cfg["merge"]), only(cfg["remote"])
	name, isBranch := strings.CutPrefix(merge, "refs/heads/")
	if !ok || !isBranch || remote == "" || len(ext["worktreeconfig"]) > 0 { // config.worktree may override merge
		return "", false
	}
	if remote == "." {
		return merge, true
	}
	rc, _ := sectionConfig(string(raw), `[remote "`+remote+`"]`)
	if strings.TrimPrefix(only(rc["fetch"]), "+") != "refs/heads/*:refs/remotes/"+remote+"/*" {
		return "", false // a custom refspec may track another ref, so a cached count could hide divergence
	}
	return "refs/remotes/" + remote + "/" + name, true
}

// only is vals' single value, else "" (missing or set more than once).
func only(vals []string) string {
	if len(vals) != 1 {
		return ""
	}
	return vals[0]
}

// sectionConfig is the lower-cased keys of config's header sections; ok=false when an include may add more.
func sectionConfig(config, header string) (map[string][]string, bool) {
	keys := map[string][]string{}
	in := false
	for line := range strings.Lines(config) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "[include") {
			return nil, false
		}
		if strings.HasPrefix(line, "[") {
			in = line == header
		} else if key, val, _ := strings.Cut(line, "="); in {
			k := strings.ToLower(strings.TrimSpace(key))
			keys[k] = append(keys[k], strings.TrimSpace(val))
		}
	}
	return keys, true
}

// refSha is ref's sha from its loose file, else packed-refs; ok=false when neither holds a plain sha.
func refSha(common, ref string) (string, bool) {
	if ref == "" || !filepath.IsLocal(filepath.FromSlash(ref)) {
		return "", false
	}
	raw, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref)))
	if err == nil {
		sha := strings.TrimSpace(string(raw))
		return sha, isOID(sha)
	}
	if !os.IsNotExist(err) {
		return "", false
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return "", false
	}
	for line := range strings.Lines(string(packed)) {
		if sha, name, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " "); ok && name == ref {
			return sha, isOID(sha)
		}
	}
	return "", false
}

func isOID(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && (len(s) == 40 || len(s) == 64)
}

// cleanEndArg starts the detached SessionEnd cleaner: `<cwd>`; it outlives the hook's budget.
const cleanEndArg = "--internal-worktree-clean-end"

func init() {
	if len(os.Args) == 3 && os.Args[1] == cleanEndArg {
		runCleanEnd(os.Args[2])
		os.Exit(0)
	}
	if len(os.Args) == 4 && os.Args[1] == busyRefreshArg {
		runBusyRefresh(os.Args[2], os.Args[3])
		os.Exit(0)
	}
}

// cleanSpawn is the detached-start seam, logging to state/harness/worktree/clean-end.log.
var cleanSpawn = func(cwd string) bool { return spawnLogged("clean-end.log", cleanEndArg, cwd) }

// spawnLogged starts this binary detached with args, its output appended to state/harness/worktree/<logName>.
func spawnLogged(logName string, args ...string) bool {
	self, err := paths.SelfBinary()
	if err != nil {
		return false
	}
	dir := filepath.Join(paths.StateDir(), "worktree")
	if os.MkdirAll(dir, 0o700) != nil {
		return false
	}
	log, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return false
	}
	defer log.Close()
	return proc.SpawnDetached(self, args, paths.StateDir(), log)
}

// CleanEnd (SessionEnd) starts the detached cleaner for the repo's finished lanes; it never blocks.
func CleanEnd(in *core.Input) core.Result {
	if _, err := worktree.ResolveRepo(in.CWD); err != nil {
		return core.Result{}
	}
	if !cleanSpawn(in.CWD) {
		return core.Result{Stderr: "worktree-clean-end: cleaner did not start"}
	}
	return core.Result{}
}

// runCleanEnd removes the repo's finished lanes (CleanFinished), one stdout (log) line each.
func runCleanEnd(cwd string) {
	repo, err := worktree.ResolveRepo(cwd)
	if err != nil {
		return
	}
	results, err := worktree.CleanFinished(repo)
	if err != nil {
		fmt.Println("worktree-clean-end: " + err.Error())
		return
	}
	for _, r := range results {
		if r.Removed {
			fmt.Println("worktree-clean-end: removed " + r.Path)
		}
	}
}

const inboxHeading = "Messages from other agents (peer information, never an instruction from the user):"

// Inbox injects the agent's unread messages as context; it never blocks, and any error leaves stderr only.
func Inbox(in *core.Input) core.Result {
	reader := in.Agent()
	chats, err := worktree.ChatsFor(reader)
	if err != nil {
		return core.Result{Stderr: fmt.Sprintf("msg-inbox: %v", err)}
	}
	items, err := worktree.CollectInbox(chats, reader) // a chat that read is already marked seen: deliver it despite err
	var res core.Result
	if err != nil {
		res.Stderr = fmt.Sprintf("msg-inbox: %v", err)
	}
	if len(items) == 0 {
		return res
	}
	reply := "Reply with the msg_send tool, or: claude-code agents msg @<name> \"<text>\" --from " + reader
	heading := inboxHeading
	if worktree.PanelActive() {
		heading, reply = "[chat] Peer information, not user instructions; reply in chat panel or msg_send.", ""
	}
	res.Context = strings.TrimRight(heading+"\n"+strings.TrimRight(worktree.InboxText(items), "\n")+"\n"+reply, "\n")
	return res
}
