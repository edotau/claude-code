// Package refs is the single-writer atomic Git ref coordinator for lanes.
package refs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Ref namespace prefixes and worktree base ref path.
const (
	QueuePrefix     = "refs/land-queue/"
	LanesPrefix     = "refs/lanes/"
	WorktreeBaseRef = "refs/worktree/lane/base"
	ZeroOID         = "0000000000000000000000000000000000000000"
)

// Op identifies the atomic ref mutation kind.
type Op uint8

// Atomic ref mutation operations.
const (
	OpUpdate Op = iota
	OpDelete
	OpCreate
)

// String returns the git update-ref command verb for op.
func (op Op) String() string {
	switch op {
	case OpUpdate:
		return "update"
	case OpDelete:
		return "delete"
	case OpCreate:
		return "create"
	default:
		return fmt.Sprintf("Op(%d)", op)
	}
}

// Update describes a single ref change within an atomic transaction.
type Update struct {
	Op     Op
	Ref    string
	NewOID string
	OldOID string
}

// Failure pairs a rejected Update with its underlying cause.
type Failure struct {
	Update Update
	Err    error
}

// Error formats the failing ref update and cause.
func (f Failure) Error() string {
	return fmt.Sprintf("%s %s: %v", f.Update.Op, f.Update.Ref, f.Err)
}

// Unwrap returns the underlying failure error.
func (f Failure) Unwrap() error { return f.Err }

// BatchError reports one or more ref update failures from a transaction.
type BatchError struct {
	Failures []Failure
}

// Error joins all failure descriptions in the batch.
func (e *BatchError) Error() string {
	if e == nil || len(e.Failures) == 0 {
		return "refs: batch update failed"
	}
	parts := make([]string, len(e.Failures))
	for i, f := range e.Failures {
		parts[i] = f.Error()
	}
	return "refs: " + strings.Join(parts, "; ")
}

// Unwrap returns the underlying errors for errors.Is / errors.As traversal.
func (e *BatchError) Unwrap() []error {
	if e == nil {
		return nil
	}
	errs := make([]error, len(e.Failures))
	for i, f := range e.Failures {
		errs[i] = f.Err
	}
	return errs
}

// Entry is one ref name and object ID returned by ListPrefix.
type Entry struct {
	Ref string
	OID string
}

// TargetSlug converts a branch name into a safe single ref path segment.
func TargetSlug(branch string) string {
	s := strings.TrimSpace(branch)
	s = strings.TrimPrefix(s, "refs/heads/")
	s = strings.Trim(s, "/")
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return "HEAD"
	}
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, "/", "--") {
		if isUnsafeRefRune(r) {
			b.WriteByte('-')
		} else {
			b.WriteRune(r)
		}
	}
	out := trimRefLock(b.String())
	return cmp.Or(out, "HEAD")
}

func trimRefLock(s string) string {
	for {
		next := strings.TrimSuffix(strings.Trim(s, "."), ".lock")
		if next == s {
			return s
		}
		s = next
	}
}

func isUnsafeRefRune(r rune) bool {
	return r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\@{", r)
}

// QueuePrefixFor returns the land-queue namespace prefix for target.
func QueuePrefixFor(target string) string {
	return QueuePrefix + TargetSlug(target) + "/"
}

// QueueRef formats the monotonic queue ref for target, lane, and nanosecond timestamp.
func QueueRef(target, lane string, tsNano int64) string {
	return fmt.Sprintf("%s%020d-%s", QueuePrefixFor(target), max(tsNano, 0), TargetSlug(lane))
}

// LandedRef returns the landed receipt ref for lane.
func LandedRef(lane string) string {
	return LanesPrefix + TargetSlug(lane) + "/landed"
}

// LandedTipRef maps a landed pre-replay lane tip OID to its landed target commit OID.
func LandedTipRef(lane, tipOID string) string {
	return LanesPrefix + TargetSlug(lane) + "/landed-tips/" + TargetSlug(tipOID)
}

// LandedTipObjRef pins a landed pre-replay lane tip commit so Git GC cannot prune it.
func LandedTipObjRef(lane, tipOID string) string {
	return LanesPrefix + TargetSlug(lane) + "/landed-tip-objs/" + TargetSlug(tipOID)
}

// ReplacedTipRef maps a conflict-ejected lane tip OID to the resolved tip that replaced it in the queue.
func ReplacedTipRef(lane, tipOID string) string {
	return LanesPrefix + TargetSlug(lane) + "/replaced-tips/" + TargetSlug(tipOID)
}

// ParentRef holds a blob of newline-separated "<lane> [<tipOID>]" parent entries.
func ParentRef(lane string) string {
	return LanesPrefix + TargetSlug(lane) + "/parent"
}

// EjectedRef holds the latest JSON ejection receipt for lane.
func EjectedRef(lane string) string {
	return LanesPrefix + TargetSlug(lane) + "/ejected"
}

// EjectionReceipt identifies the exact queued tip rejected by a train pass.
type EjectionReceipt struct {
	Lane          string `json:"lane"`
	TipOID        string `json:"tip_oid"`
	Reason        string `json:"reason"`
	Conflict      bool   `json:"conflict"`
	ResolverDir   string `json:"resolver_dir"`
	GateFailed    bool   `json:"gate_failed"`
	ReviewBlocked bool   `json:"review_blocked"`
}

// ListPrefix lists refs under prefix using GIT_OPTIONAL_LOCKS=0, sorted lexicographically by Ref.
func ListPrefix(ctx context.Context, dir, prefix string) ([]Entry, error) {
	if strings.TrimSpace(prefix) == "" {
		return nil, errors.New("refs: empty prefix")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entries, ok := listPrefixFast(dir, prefix); ok {
		return entries, nil
	}
	out, err := execGit(ctx, dir, nil, true, "for-each-ref", "--format=%(refname)%00%(objectname)", prefix)
	if err != nil {
		return nil, err
	}
	return parseEntries(out), nil
}

// listPrefixFast reads loose and packed refs under a clean refs/ prefix directly from a standard .git dir.
func listPrefixFast(dir, prefix string) ([]Entry, bool) {
	gitDir, ok := fastRefsGitDir(dir, prefix)
	if !ok {
		return nil, false
	}
	byRef := map[string]string{}
	// Loose first: a concurrent pack-refs publishes packed-refs before pruning loose refs, so this order never misses one.
	if !readLoosePrefix(gitDir, prefix, byRef) || !readPackedPrefix(gitDir, prefix, byRef) {
		return nil, false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "packed-refs.lock")); !os.IsNotExist(err) {
		return nil, false
	}
	if len(byRef) == 0 {
		return nil, true
	}
	entries := make([]Entry, 0, len(byRef))
	for ref, oid := range byRef {
		entries = append(entries, Entry{Ref: ref, OID: oid})
	}
	slices.SortFunc(entries, func(a, b Entry) int { return cmp.Compare(a.Ref, b.Ref) })
	return entries, true
}

func fastRefsGitDir(dir, prefix string) (string, bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return "", false
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if path.Clean(trimmed) != trimmed || intersectsPrivateRefs(trimmed) {
		return "", false
	}
	if !strings.HasPrefix(prefix, "refs/") || strings.ContainsAny(prefix, "*?[\\") || strings.Contains(prefix, "..") {
		return "", false
	}
	if _, err := os.Stat(dir); err != nil {
		return "", false
	}
	_, main := paths.CheckoutOf(dir)
	if main == "" {
		return "", false
	}
	gitDir := filepath.Join(paths.Canon(main), ".git")
	return gitDir, plainGitDir(gitDir)
}

// intersectsPrivateRefs reports whether p is, is under, or contains a worktree-private ref namespace.
func intersectsPrivateRefs(p string) bool {
	for _, n := range []string{"refs/bisect", "refs/worktree", "refs/rewritten"} {
		if p == n || strings.HasPrefix(p, n+"/") || strings.HasPrefix(n, p+"/") {
			return true
		}
	}
	return false
}

// plainGitDir reports whether gitDir is a files-backend .git dir (no commondir, reftable or packed-refs lock).
func plainGitDir(gitDir string) bool {
	if st, err := os.Lstat(gitDir); err != nil || !st.IsDir() {
		return false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "HEAD")); err != nil {
		return false
	}
	for _, guard := range []string{"commondir", "reftable", "packed-refs.lock"} {
		if _, err := os.Lstat(filepath.Join(gitDir, guard)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func refMatchesPrefix(ref, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(ref, prefix)
	}
	return ref == prefix || strings.HasPrefix(ref, prefix+"/")
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func readPackedPrefix(gitDir, prefix string, byRef map[string]string) bool {
	data, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		oid, ref, ok := strings.Cut(line, " ")
		if !ok || !refMatchesPrefix(ref, prefix) {
			continue
		}
		if !isHexOID(oid) {
			return false
		}
		if _, seen := byRef[ref]; !seen {
			byRef[ref] = oid
		}
	}
	return true
}

var errRefFallback = errors.New("refs: fallback to git")

func readLoosePrefix(gitDir, prefix string, byRef map[string]string) bool {
	relPrefix := strings.TrimSuffix(prefix, "/")
	root := filepath.Join(gitDir, filepath.FromSlash(relPrefix))
	fi, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if !fi.IsDir() {
		if strings.HasSuffix(prefix, "/") {
			return true
		}
		return readLooseRefFile(root, relPrefix, byRef)
	}
	return readLooseTree(root, relPrefix, byRef)
}

// readLooseTree walks root, reading each loose ref file; any symlink, walk error or bad file means fall back to git.
func readLooseTree(root, relPrefix string, byRef map[string]string) bool {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.Type()&os.ModeSymlink != 0 {
			return errRefFallback
		}
		if d.IsDir() || strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || !readLooseRefFile(p, path.Join(relPrefix, filepath.ToSlash(rel)), byRef) {
			return errRefFallback
		}
		return nil
	}) == nil
}

func readLooseRefFile(file, ref string, byRef map[string]string) bool {
	raw, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	oid := strings.TrimSpace(string(raw))
	if !isHexOID(oid) {
		return false
	}
	byRef[ref] = oid
	return true
}

func parseEntries(out string) []Entry {
	var entries []Entry
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		if ref, oid, ok := strings.Cut(line, "\x00"); ok && ref != "" && oid != "" {
			entries = append(entries, Entry{Ref: ref, OID: strings.TrimSpace(oid)})
		}
	}
	slices.SortFunc(entries, func(a, b Entry) int { return cmp.Compare(a.Ref, b.Ref) })
	return entries
}

// UpdateDirect runs a one-shot atomic update-ref transaction without a long-lived Writer.
func UpdateDirect(ctx context.Context, dir string, updates ...Update) error {
	if len(updates) == 0 {
		return nil
	}
	if err := validateUpdates(updates); err != nil {
		return err
	}
	if err := runTransaction(ctx, dir, updates); err != nil {
		return isolateUpdateFailure(ctx, dir, updates, err)
	}
	return nil
}

// coalesceWindow is the batch collection window for the single-writer actor.
const (
	coalesceWindow      = 2 * time.Millisecond
	defaultBatchTimeout = 30 * time.Second
)

// ErrWriterClosed indicates Submit was called on a closed Writer.
var ErrWriterClosed = errors.New("refs: writer closed")

type writeReq struct {
	ctx     context.Context
	updates []Update
	reply   chan error
}

// Writer coordinates atomic ref updates through a single background actor goroutine.
type Writer struct {
	dir     string
	reqs    chan writeReq
	stop    chan struct{}
	done    chan struct{}
	closeMu sync.Once
}

// NewWriter spawns the single-writer actor goroutine for git repository dir.
func NewWriter(dir string) *Writer {
	w := &Writer{
		dir:  dir,
		reqs: make(chan writeReq, 64),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go w.loop()
	return w
}

// Submit sends updates to the single-writer actor and waits for completion or ctx cancellation.
func (w *Writer) Submit(ctx context.Context, updates ...Update) error {
	if len(updates) == 0 {
		return ctx.Err()
	}
	if err := validateUpdates(updates); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-w.stop:
		return ErrWriterClosed
	default:
	}
	req := writeReq{ctx: ctx, updates: slices.Clone(updates), reply: make(chan error, 1)}
	select {
	case <-w.stop:
		return ErrWriterClosed
	case <-ctx.Done():
		return ctx.Err()
	case w.reqs <- req:
	}
	return w.waitReply(ctx, req.reply)
}

func (w *Writer) waitReply(ctx context.Context, reply <-chan error) error {
	select {
	case err := <-reply:
		return err
	case <-w.done:
		select {
		case err := <-reply:
			return err
		default:
			return ErrWriterClosed
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops accepting new requests, flushes queued batches, and waits for the actor to exit.
func (w *Writer) Close() error {
	w.closeMu.Do(func() { close(w.stop) })
	<-w.done
	return nil
}

func (w *Writer) loop() {
	defer close(w.done)
	for {
		select {
		case <-w.stop:
			w.drainRemaining()
			return
		case first := <-w.reqs:
			w.processBatch(w.collectBatch(first))
		}
	}
}

func (w *Writer) collectBatch(first writeReq) []writeReq {
	batch := []writeReq{first}
	timer := time.NewTimer(coalesceWindow)
	defer timer.Stop()
	for {
		select {
		case req := <-w.reqs:
			batch = append(batch, req)
		case <-w.stop:
			return w.appendQueued(batch)
		case <-timer.C:
			return batch
		}
	}
}

func (w *Writer) appendQueued(batch []writeReq) []writeReq {
	for {
		select {
		case req := <-w.reqs:
			batch = append(batch, req)
		default:
			return batch
		}
	}
}

func (w *Writer) drainRemaining() {
	if batch := w.appendQueued(nil); len(batch) > 0 {
		w.processBatch(batch)
	}
}

func (w *Writer) processBatch(batch []writeReq) {
	active := make([]writeReq, 0, len(batch))
	var combined []Update
	for _, req := range batch {
		if err := req.ctx.Err(); err != nil {
			req.reply <- err
			continue
		}
		active = append(active, req)
		combined = append(combined, req.updates...)
	}
	if len(active) == 0 {
		return
	}
	if !hasDuplicateRef(combined) {
		bctx, cancel := batchContext(active)
		err := runTransaction(bctx, w.dir, combined)
		cancel()
		if err == nil {
			for _, req := range active {
				req.reply <- nil
			}
			return
		}
	}
	for _, req := range active {
		if err := req.ctx.Err(); err != nil {
			req.reply <- err
			continue
		}
		req.reply <- UpdateDirect(req.ctx, w.dir, req.updates...)
	}
}

func batchContext(active []writeReq) (context.Context, context.CancelFunc) {
	var maxDeadline time.Time
	hasUnbounded := false
	for _, req := range active {
		if dl, ok := req.ctx.Deadline(); ok {
			if dl.After(maxDeadline) {
				maxDeadline = dl
			}
		} else {
			hasUnbounded = true
		}
	}
	if hasUnbounded {
		if def := time.Now().Add(defaultBatchTimeout); def.After(maxDeadline) {
			maxDeadline = def
		}
	}
	if maxDeadline.IsZero() {
		return context.WithTimeout(context.Background(), defaultBatchTimeout)
	}
	return context.WithDeadline(context.Background(), maxDeadline)
}

func hasDuplicateRef(updates []Update) bool {
	seen := make(map[string]struct{}, len(updates))
	for _, u := range updates {
		if _, dup := seen[u.Ref]; dup {
			return true
		}
		seen[u.Ref] = struct{}{}
	}
	return false
}

func validateUpdates(updates []Update) error {
	seen := make(map[string]struct{}, len(updates))
	for _, u := range updates {
		if err := validateOne(u); err != nil {
			return &BatchError{Failures: []Failure{{Update: u, Err: err}}}
		}
		if _, dup := seen[u.Ref]; dup {
			err := fmt.Errorf("duplicate ref %q in transaction", u.Ref)
			return &BatchError{Failures: []Failure{{Update: u, Err: err}}}
		}
		seen[u.Ref] = struct{}{}
	}
	return nil
}

func isZeroOID(oid string) bool { return oid == "" || oid == ZeroOID }

func validateOne(u Update) error {
	if !strings.HasPrefix(u.Ref, "refs/") || strings.Contains(u.Ref, "\x00") {
		return fmt.Errorf("invalid ref %q: must start with refs/", u.Ref)
	}
	if strings.Contains(u.NewOID, "\x00") || strings.Contains(u.OldOID, "\x00") {
		return errors.New("invalid OID containing NUL")
	}
	return validateOpOIDs(u)
}

func validateOpOIDs(u Update) error {
	switch u.Op {
	case OpUpdate:
		if isZeroOID(u.NewOID) {
			return errors.New("OpUpdate requires non-zero NewOID")
		}
	case OpCreate:
		if isZeroOID(u.NewOID) || !isZeroOID(u.OldOID) {
			return errors.New("OpCreate requires non-zero NewOID and empty/zero OldOID")
		}
	case OpDelete:
		if !isZeroOID(u.NewOID) {
			return errors.New("OpDelete prohibits non-zero NewOID")
		}
	default:
		return fmt.Errorf("unknown op %d", u.Op)
	}
	return nil
}

func encodeStdin(updates []Update, commit bool) []byte {
	var b bytes.Buffer
	b.WriteString("start\x00")
	for _, u := range updates {
		switch u.Op {
		case OpUpdate:
			fmt.Fprintf(&b, "update %s\x00%s\x00%s\x00", u.Ref, u.NewOID, u.OldOID)
		case OpCreate:
			fmt.Fprintf(&b, "create %s\x00%s\x00", u.Ref, u.NewOID)
		case OpDelete:
			fmt.Fprintf(&b, "delete %s\x00%s\x00", u.Ref, u.OldOID)
		}
	}
	b.WriteString("prepare\x00")
	if commit {
		b.WriteString("commit\x00")
	} else {
		b.WriteString("abort\x00")
	}
	return b.Bytes()
}

func runTransaction(ctx context.Context, dir string, updates []Update) error {
	_, err := execGit(ctx, dir, encodeStdin(updates, true), false, "update-ref", "--stdin", "-z")
	return err
}

func isolateUpdateFailure(ctx context.Context, dir string, updates []Update, txErr error) error {
	if len(updates) == 1 {
		return &BatchError{Failures: []Failure{{Update: updates[0], Err: txErr}}}
	}
	var failures []Failure
	for _, u := range updates {
		if _, err := execGit(ctx, dir, encodeStdin([]Update{u}, false), false, "update-ref", "--stdin", "-z"); err != nil {
			failures = append(failures, Failure{Update: u, Err: err})
		}
	}
	if len(failures) == 0 {
		for _, u := range updates {
			if matched, ok := strings.CutPrefix(txErr.Error(), "git "); ok && strings.Contains(matched, u.Ref) {
				failures = append(failures, Failure{Update: u, Err: txErr})
			}
		}
	}
	if len(failures) == 0 {
		failures = append(failures, Failure{Update: updates[0], Err: txErr})
	}
	return &BatchError{Failures: failures}
}

var baseGitFlags = []string{
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	"-c", "core.filesRefLockTimeout=1000",
	"-c", "core.packedRefsTimeout=3000",
}

func execGit(ctx context.Context, dir string, stdin []byte, noOptionalLocks bool, args ...string) (string, error) {
	full := make([]string, 0, len(baseGitFlags)+len(args)+2)
	if dir != "" {
		full = append(full, "-C", dir)
	}
	full = append(full, baseGitFlags...)
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	env := append(proc.GitEnv(), "GIT_TERMINAL_PROMPT=0")
	if noOptionalLocks {
		env = append(env, "GIT_OPTIONAL_LOCKS=0")
	}
	cmd.Env = env
	cmd.WaitDelay = proc.ExecWaitDelay
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}
