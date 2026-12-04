package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/catalog"
)

// hasBank is bankExists behind a seam; tests count the bank probes one start makes.
var hasBank = bankExists

// StartSession records the session root, renders the bank surface and advances the chain; mark times steps (nil ok).
func StartSession(sessionID, cwd string, now time.Time, mark func(leg string, start time.Time)) string {
	if mark == nil {
		mark = func(string, time.Time) {}
	}
	t := time.Now()
	probe := &revParse{dir: cwd} // the root record and the native link share one git probe of cwd
	recordSessionRoot(sessionID, cwd, probe)
	mark("root", t)
	t = time.Now()
	had := hasBank()
	prefix, banked := maybeAutoInit(cwd, had) // the gate probe; a scaffold and the surface re-probe
	mark("init", t)
	if !had {
		probe = nil // a scaffold may have made a repo git would now find for cwd
	}
	if t = time.Now(); !IsUpdateChild() {
		linkNativeFor(cwd, probe) // after the scaffold, so the link targets the store Init named (origin record in the vault)
		mark("link", t)
	}
	t = time.Now()
	chain := filepath.Join(paths.MemoryStateDir(), "last-session")
	out := sessionSurfaceText(cwd, prefix, chain, sessionID, now, doctorNoticeAt)
	mark("surface", t)
	if t = time.Now(); !IsUpdateChild() {
		startWorkers(cwd, sessionID, now, banked)
		mark("workers", t)
		t = time.Now()
		// Every SessionStart (startup, resume, clear, compact) restarts what recall treats as already in context.
		resetSeen(sessionID, out)
		mark("seen", t)
	}
	// An update worker is never the next "previous session"; a non-UUID (probe) id must not clobber the pointer.
	if t = time.Now(); looksLikeSessionID(sessionID) && !IsUpdateChild() {
		writeChain(chain, sessionID)
		mark("chain", t)
	}
	return out
}

// SessionText is StartSession's text for an audit: no scaffold, link, workers, seen reset or chain write.
func SessionText(sessionID, cwd string, now time.Time) string {
	return sessionSurfaceText(cwd, "", filepath.Join(paths.MemoryStateDir(), "last-session"), sessionID, now, func(time.Time) string { return doctorNotice() })
}

// sessionSurfaceText renders the start-of-session note and (when a bank exists) its surface.
func sessionSurfaceText(cwd, prefix, chain, sessionID string, now time.Time, notice func(time.Time) string) string {
	if surface := sessionSurface(cwd); surface != "" {
		text := assets.MemoryBankLoadNote(prefix) + chainNote(chain, sessionID, now) + notice(now)
		return strings.TrimSpace(text) + "\n\n" + surface
	}
	// a fresh scaffold has no surface yet; still say where the bank went
	return strings.TrimSpace(prefix)
}

// catchupEvery spaces the sweep wake-ups, so a burst of starts spawns one sweep instead of one each.
const catchupEvery = 10 * time.Minute

// startWorkers queues the daily dream and wakes the catch-up sweep that drains the queue; banked is cwd's bank probe.
func startWorkers(cwd, sessionID string, now time.Time, banked bool) {
	queued := false
	if banked && dreamDue(now) {
		j := job{Kind: "dream", Key: now.Format(time.DateOnly), CWD: cwd, Args: []string{"memory", "update", "--dream", "--cwd", cwd, "--trigger", "session-start"}}
		var err error
		if queued, err = enqueue(j); err != nil {
			fmt.Fprintf(os.Stderr, "memory-start: queue dream: %v\n", err)
		}
	}
	claimed := false
	wake := queued || queuedDue(now)
	if !wake && looksLikeSessionID(sessionID) {
		claimed = catalog.ClaimEvery(catchupStamp, catchupEvery, now)
		wake = claimed
	}
	if wake && !spawn.catchup(cwd, sessionID) {
		fmt.Fprintln(os.Stderr, "memory-start: wake catchup worker failed")
		if claimed { // the slot is for a started sweep; a failed spawn frees it for the next start
			_ = os.Remove(filepath.Join(paths.StateDir(), "preflight", catchupStamp))
		}
	}
}

// catchupStamp names catalog.ClaimEvery's stamp file under StateDir()/preflight.
const catchupStamp = "memory-catchup"

// chainNote appends the previous-session pointer and any catch-up/attention note, or "" with no chain entry.
func chainNote(chain, sessionID string, now time.Time) string {
	prevID, ok := readChain(chain)
	if !ok {
		return ""
	}
	note := ""
	if prevID != sessionID {
		note = assets.MemoryPreviousSession(prevID)
	}
	if res, ok := readUpdateResult(prevID); ok && res.needsAttention(now) {
		note += assets.MemoryUpdateRecovery(prevID, res.status, res.log)
	}
	return note
}

// readChain reads the previous session id from the first line.
func readChain(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	id, _, _ := strings.Cut(string(b), "\n")
	id = strings.TrimSpace(id)
	return id, id != ""
}

func writeChain(path, sessionID string) {
	if err := paths.AtomicWriteNoSync(path, []byte(sessionID+"\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "session-start: write chain %s: %v\n", path, err)
	}
}

// maybeAutoInit scaffolds a bank for bank-less safe roots; returns a notice on a fresh scaffold and cwd's bank probe.
func maybeAutoInit(cwd string, banked bool) (string, bool) {
	if cwd == "" || banked || !scaffoldSafe(cwd) {
		return "", banked
	}
	dir, err := Init()
	banked = hasBank() // a scaffold, even a failed partial one, changes the answer
	if err != nil {
		return "", banked
	}
	return assets.MemoryScaffoldNote(dir), banked
}

// scaffoldSafe: the config dir, a dir already carrying .claude/, or a git TOPLEVEL (a subdir would misplace the bank).
func scaffoldSafe(cwd string) bool {
	if paths.SamePath(cwd, paths.ConfigDir()) {
		return true
	}
	if fi, err := os.Stat(filepath.Join(cwd, ".claude")); err == nil && fi.IsDir() {
		return true
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git")); err != nil {
		return false
	}
	top := GitToplevel(cwd)
	return top != "" && paths.SamePath(top, cwd)
}

// compactRecord is what PreCompact leaves for the next SessionStart(compact).
type compactRecord struct {
	Trigger string `json:"trigger"`
	Pct     int    `json:"pct"`
	At      string `json:"at"`
}

func compactRecordPath(sessionID string) string {
	return filepath.Join(paths.StateDir(), "compact", filepath.Base(sessionID)+".json")
}

// WriteCompactRecord notes the compaction for the next start; errors go to stderr only.
func WriteCompactRecord(sessionID, trigger string, pct int, now time.Time) {
	b, err := json.Marshal(compactRecord{Trigger: trigger, Pct: pct, At: now.Format(time.RFC3339)})
	if err == nil {
		path := compactRecordPath(sessionID)
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = paths.AtomicWrite(path, b, 0o600)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "context-steward: compact record: %v\n", err)
	}
}

// takeCompactRecord reads and deletes the session's compact record; ok is false when none was left.
func takeCompactRecord(sessionID string) (r compactRecord, ok bool) {
	path := compactRecordPath(sessionID)
	b, err := os.ReadFile(path)
	if err != nil {
		return r, false
	}
	_ = os.Remove(path)
	return r, json.Unmarshal(b, &r) == nil
}

// newestHandoff is the store's most recently modified model-written handoff within maxAge, or "".
func newestHandoff(now time.Time, maxAge time.Duration) string {
	dir := paths.MemorySubDir("handoffs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestMod := "", time.Time{}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || e.IsDir() || filepath.Ext(e.Name()) != ".md" || now.Sub(fi.ModTime()) > maxAge {
			continue
		}
		if generatedHandoff().MatchString(e.Name()) {
			continue
		}
		if fi.ModTime().After(bestMod) {
			best, bestMod = filepath.Join(dir, e.Name()), fi.ModTime()
		}
	}
	return best
}

// ResumeNote is the compact/clear start line: the compaction record, a model-written handoff, then the generated one.
func ResumeNote(source, sessionID, cwd string, now time.Time) string {
	var parts []string
	if source == "compact" {
		if r, ok := takeCompactRecord(sessionID); ok {
			parts = append(parts, compactedText(r))
		}
	}
	model := newestHandoff(now, 24*time.Hour)
	if source == "compact" { // only this session's own steward handoff, never a peer's
		model = StewardHandoff(sessionID, now)
	}
	if model != "" {
		parts = append(parts, "handoff: "+model)
	}
	if gen, _ := newestFile(sessionCompactHandoffs(sessionID), now, 24*time.Hour); gen != "" && model != "" {
		parts = append(parts, "generated handoff: "+gen)
	} else if gen != "" {
		parts = append(parts, "handoff: "+gen)
	}
	return strings.Join(parts, "; ")
}

// StewardHandoffBodyBudget reserves the path and truncation notice within the caller's remaining byte budget.
func StewardHandoffBodyBudget(sessionID string, now time.Time, budget int) string {
	p := StewardHandoff(sessionID, now)
	b, err := os.ReadFile(p)
	if p == "" || err != nil || !strings.HasPrefix(string(b), handoffIdentity(sessionID)+"\n") {
		return ""
	}
	body := strings.TrimSpace(string(b))
	prefix := "Session handoff (" + p + "):\n"
	notice := "\n[handoff truncated; read the path above]"
	if budget < len(prefix)+len(notice) {
		notice = "[handoff truncated; read " + p + "]" // no header is shown here, so the notice names the path
		if len(notice) > budget {
			notice = "[handoff truncated; read the handoff path below]"
		}
		if len(notice) > budget {
			return ""
		}
		return notice
	}
	if len(prefix)+len(body) > budget {
		body = strings.ToValidUTF8(body[:budget-len(prefix)-len(notice)], "") + notice
	}
	return prefix + body
}

// compactedText renders "compacted (auto, 91%) at 14:02", dropping what the record lacks.
func compactedText(r compactRecord) string {
	var detail []string
	if r.Trigger != "" {
		detail = append(detail, r.Trigger)
	}
	if r.Pct > 0 {
		detail = append(detail, strconv.Itoa(r.Pct)+"%")
	}
	text := "compacted"
	if len(detail) > 0 {
		text += " (" + strings.Join(detail, ", ") + ")"
	}
	if at, err := time.Parse(time.RFC3339, r.At); err == nil {
		text += " at " + at.Local().Format("15:04")
	}
	return text
}

func prunableSessionState(name string) bool {
	for _, prefix := range []string{"count-", "stamp-", "watch-", "handoff-run-"} {
		if strings.HasPrefix(name, prefix) && !strings.HasSuffix(name, ".lock") { // a live session's lock looks old
			return true
		}
	}
	for _, prefix := range []string{"update-", "dream-", "catchup-", "sync-"} {
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".log") {
			return true
		}
	}
	return false
}

// staleSessionRoot reports a root-<id>, tags-<id>.* or <prefix>-<id>.lock file whose session has no newer file.
func staleSessionRoot(dir, name string, cutoff time.Time) bool {
	base, isLock := strings.CutSuffix(name, ".lock")
	id, ok := strings.CutPrefix(base, "root-")
	for _, prefix := range []string{"count-", "stamp-", "watch-"} {
		if rest, found := strings.CutPrefix(base, prefix); found && isLock {
			id, ok = rest, true
		}
	}
	if rest, found := strings.CutPrefix(name, "tags-"); found { // a session's tags files age out together
		id, ok = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(rest, ".lock"), ".off"), ".jsonl"), true
	}
	if !ok {
		return false
	}
	// name first: a fresh file needs one stat, not five
	for _, sibling := range []string{name, "count-" + id, "stamp-" + id, "watch-" + id, "tags-" + id + ".jsonl", "tags-" + id + ".jsonl.off"} {
		if fi, err := os.Stat(filepath.Join(dir, sibling)); err == nil && !fi.ModTime().Before(cutoff) {
			return false
		}
	}
	return true
}

// sessionRootLockWait bounds how long a hook waits for a racing repair to finish.
var sessionRootLockWait = 5 * time.Second

func sessionRootPath(sessionID string) string {
	return filepath.Join(paths.MemoryStateDir(), "root-"+filepath.Base(sessionID))
}

// SessionRoot uses the launch repository when available, otherwise the hook payload cwd.
func SessionRoot(sessionID, cwd string) string {
	if !looksLikeSessionID(sessionID) || IsUpdateChild() {
		return cwd
	}
	data, err := os.ReadFile(sessionRootPath(sessionID))
	root := strings.TrimSpace(string(data))
	if err != nil || !filepath.IsAbs(root) {
		return cwd
	}
	return filepath.Clean(root)
}

// sessionRootFor is cwd's git toplevel, else its store origin, else its absolute path; git via probe.
func sessionRootFor(cwd string, probe *revParse) string {
	root := probe.toplevel(cwd)
	switch {
	case root == "": // not a work tree: git's main-checkout probe would fail the same way
		root = resolveWith(cwd, func(string) (string, bool) { return "", true })
	case paths.SamePath(root, paths.MemoryStoreDir()):
		root = resolveWith(cwd, probe.main)
	}
	if root == "" {
		root, _ = filepath.Abs(cwd)
	}
	return root
}

// recordSessionRoot preserves the first SessionStart root across resume and compaction; git via probe.
func recordSessionRoot(sessionID, cwd string, probe *revParse) {
	if !looksLikeSessionID(sessionID) || IsUpdateChild() || SessionRoot(sessionID, "") != "" {
		return
	}
	root := sessionRootFor(cwd, probe)
	if root == "" {
		return
	}
	if err := writeSessionRoot(sessionID, root); err != nil {
		fmt.Fprintf(os.Stderr, "memory-start: record session root: %v\n", err)
	}
}

// writeSessionRoot writes root under a per-session lock, rechecking inside it, so racing hooks keep one first root.
func writeSessionRoot(sessionID, root string) error {
	path := sessionRootPath(sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	ran, err := paths.TryFileLock(path+".lock", sessionRootLockWait, func() error {
		if SessionRoot(sessionID, "") != "" {
			return nil
		}
		return paths.AtomicWriteNoSync(path, []byte(root+"\n"), 0o600)
	})
	if err == nil && !ran {
		err = fmt.Errorf("%w: %s.lock", paths.ErrLockTimeout, path)
	}
	return err
}

// sessionRoot is the transcript's recorded SessionStart root, else its project's cwd; "" if neither is known.
func sessionRoot(path string) string {
	if root := SessionRoot(strings.TrimSuffix(filepath.Base(path), ".jsonl"), ""); root != "" {
		return root
	}
	return projectCWD(path)
}

// projectCWD is the first cwd whose slug names the transcript's project dir; a session's first cwd may be elsewhere.
func projectCWD(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	slug, found := filepath.Base(filepath.Dir(path)), ""
	_ = transcript.EachLine(f, func(line []byte) {
		var rec struct {
			CWD string `json:"cwd"`
		}
		if found == "" && json.Unmarshal(line, &rec) == nil && rec.CWD != "" && paths.ProjectSlug(rec.CWD) == slug {
			found = rec.CWD
		}
	})
	return found
}

// LiveTranscript is <id>.jsonl under the cwd's project, else any project; "" for a blank id or no file (a no-op).
func LiveTranscript(cwd, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	id := filepath.Base(sessionID)
	if !strings.HasSuffix(id, ".jsonl") {
		id += ".jsonl"
	}
	projects := filepath.Join(paths.ConfigDir(), "projects")
	if p := filepath.Join(projects, paths.ProjectSlug(cwd), id); paths.IsFile(p) {
		return p
	}
	entries, _ := os.ReadDir(projects) // sorted by name, as Glob's matches are
	for _, e := range entries {
		p := filepath.Join(projects, e.Name(), id)
		if _, err := os.Lstat(p); err == nil {
			return p
		}
	}
	return ""
}

// Surface caps: a budget under hooks' 9,500-char additionalContext cap (~1,000 left for the note).
const (
	totalCapChars = 8500
	indexCapChars = 2500
)

// focusCapChars caps the injected focus section so the index and catalog pointer keep their room.
const focusCapChars = 1200

// sessionSurface is the capped session preload: the one bank's focus plus a pointer to the catalog, whatever root is.
func sessionSurface(root string) string {
	var parts []string
	if _, err := os.Stat(filepath.Join(paths.MemoryStoreDir(), routerFile)); err == nil {
		parts = append(parts, assets.MemoryCatalogPointer(filepath.Join(paths.MemoryStoreDir(), routerFile)))
	}
	if bankExists() { // the header alone still names the bank when there is no focus text yet
		head := assets.MemoryBankHeading(paths.MemorySubDir(""))
		if focus := repoFocus(); len(focus) > 0 {
			head += "\n" + strings.Join(focus, "\n\n")
		}
		parts = append(parts, capChars(head, focusCapChars))
	}
	if !nativeLinked(root, paths.MemorySubDir("")) { // Claude Code is reading another dir: carry the store's index ourselves
		if data, err := os.ReadFile(nativeIndex()); err == nil && len(data) > 0 {
			parts = append(parts, capChars(assets.MemoryNativeContext(strings.TrimSpace(string(data))), indexCapChars))
		}
	}
	return capChars(strings.Join(parts, "\n\n"), totalCapChars)
}

// repoFocus is a bank's injected sections: activeContext focus/blockers/next steps and progress "In Progress".
func repoFocus() []string {
	var focus []string
	if data, err := os.ReadFile(Path("activeContext.md")); err == nil {
		heads := []string{"Current Focus", "Blockers", "Next Steps"}
		for i, sec := range sectionBodies(string(data), heads...) {
			if sec != "" {
				focus = append(focus, "## "+heads[i]+"\n"+sec)
			}
		}
	}
	if data, err := os.ReadFile(Path("progress.md")); err == nil {
		if sec := sectionBody(string(data), "In Progress"); sec != "" {
			focus = append(focus, "## In Progress\n"+sec)
		}
	}
	return focus
}

// nativeLinked reports whether Claude Code's native memory dir for root is the symlink into dir.
func nativeLinked(root, dir string) bool {
	clean := filepath.Clean(root)
	r := clean
	if known, ok := nativeRoots.Load(clean); ok {
		r = known.(string)
	} else if top, _ := gitMain(clean); top != "" {
		r = paths.CanonDeep(top)
		nativeRoots.Store(clean, r)
	}
	target := nativeLinkTarget(projectsMemory(paths.ProjectSlug(r)))
	return target != "" && paths.SamePath(target, dir)
}

// sectionBody is the text under "## heading" up to the next "## " heading; "" when absent or empty.
func sectionBody(text, heading string) string { return sectionBodies(text, heading)[0] }

// sectionBodies is sectionBody per heading from one heading scan, so a "## " line inside a fence never ends a section.
func sectionBodies(text string, headings ...string) []string {
	_, body := textutil.StripFrontMatter([]byte(text))
	var heads []textutil.Heading
	for _, h := range textutil.Headings(body) {
		if h.Level == 2 && h.Text != "" { // a bare "## " has no title
			heads = append(heads, h)
		}
	}
	out := make([]string, len(headings))
	for n, heading := range headings {
		for i, h := range heads {
			if !strings.EqualFold(h.First, heading) {
				continue
			}
			end := len(body)
			if i+1 < len(heads) {
				end = heads[i+1].Start
			}
			out[n] = strings.TrimSpace(string(body[h.End:end]))
			break
		}
	}
	return out
}

const truncatedNotice = "\n<!-- (surface truncated) -->"

// capChars cuts s to at most max runes (marker included) at the last whole line.
func capChars(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	room := max - len([]rune(truncatedNotice))
	if room <= 0 {
		return ""
	}
	cut := string(r[:room])
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i]
	}
	return cut + truncatedNotice
}

// fileRevParse answers mainProbeArgs from .git files, no fork; ok is false but for a plain repo or linked worktree.
func fileRevParse(dir string) (string, bool) {
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT"} {
		if os.Getenv(k) != "" {
			return "", false
		}
	}
	top, _ := paths.CheckoutOf(dir)
	common, ok := commonGitDir(top)
	if !ok {
		return "", false
	}
	top, err1 := filepath.EvalSymlinks(top)
	common, err2 := filepath.EvalSymlinks(common)
	if err1 != nil || err2 != nil {
		return "", false
	}
	return top + "\n" + common + "\n", true
}

// commonGitDir is the repo's common git dir for the checkout at top: its .git dir, or a worktree's commondir.
func commonGitDir(top string) (string, bool) {
	if top == "" {
		return "", false
	}
	common := filepath.Join(top, ".git")
	fi, err := os.Lstat(common)
	if err != nil {
		return "", false
	}
	if !fi.IsDir() {
		data, err := os.ReadFile(common)
		ptr, found := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
		if ptr = strings.TrimSpace(ptr); err != nil || !found || !filepath.IsAbs(ptr) {
			return "", false
		}
		common = filepath.Clean(ptr)
		if rel, err := os.ReadFile(filepath.Join(common, "commondir")); err == nil {
			common = filepath.Join(common, strings.TrimSpace(string(rel)))
		}
	}
	if _, err = os.Stat(filepath.Join(common, "HEAD")); err != nil {
		return "", false
	}
	cfg, _ := os.ReadFile(filepath.Join(common, "config"))
	// core.worktree or core.bare move the toplevel away from the .git parent: leave those to git itself
	return common, !coreLayoutKey.Match(cfg)
}

// coreLayoutKey matches a config line setting worktree or bare = true (the keys that move the toplevel).
var coreLayoutKey = regexp.MustCompile(`(?mi)^\s*(worktree\s*=|bare\s*=\s*true\b)`)

// Drift compares h with the live tree at cwd: status revision vs HEAD, missing work commits, dirty files.
func Drift(h Handoff, cwd string) []string {
	if _, err := gitOut(cwd, "rev-parse", "--git-dir"); err != nil {
		return []string{"drift: " + cwd + " is not a git checkout; the handoff cannot be compared"}
	}
	var out []string
	head, _ := gitOut(cwd, "rev-parse", "HEAD")
	branch, _ := gitOut(cwd, "branch", "--show-current")
	if rev := h.Status.Rev; rev != "" {
		if _, err := gitOut(cwd, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
			out = append(out, "drift: status revision "+rev+" is not in this checkout")
		} else if line := revDrift(cwd, rev, branch, head[:min(len(head), 9)]); line != "" {
			out = append(out, line)
		}
	}
	for _, w := range h.WorkDone {
		if w.Commit == "" {
			continue
		}
		if _, err := gitOut(cwd, "cat-file", "-e", w.Commit+"^{commit}"); err != nil {
			out = append(out, "drift: work commit "+w.Commit+" is missing ("+w.What+")")
		}
	}
	if st, _ := gitOut(cwd, "status", "--porcelain"); st != "" {
		lines := strings.Split(st, "\n")
		out = append(out, fmt.Sprintf("drift: %d dirty file(s): %s", len(lines), strings.Join(lines[:min(len(lines), 5)], ", ")))
	}
	return out
}

// revDrift reports HEAD ahead of, behind (rolled back) or diverged from rev; "" when they match.
func revDrift(cwd, rev, branch, head string) string {
	lr, _ := gitOut(cwd, "rev-list", "--left-right", "--count", rev+"...HEAD")
	// left counts commits only in rev, right counts commits only in HEAD
	behind, ahead, _ := strings.Cut(lr, "\t")
	switch {
	case lr == "":
		return ""
	case behind != "0" && ahead != "0":
		return fmt.Sprintf("drift: %s diverged from the status revision %s: %s behind, %s ahead (HEAD %s)", branch, rev, behind, ahead, head)
	case behind != "0":
		return fmt.Sprintf("drift: %s is %s commit(s) behind the status revision %s (HEAD %s)", branch, behind, rev, head)
	case ahead != "0":
		return fmt.Sprintf("drift: %s commit(s) on %s since the status revision %s (HEAD %s)", ahead, branch, rev, head)
	}
	return ""
}

// TypedHandoffBody is the session's typed handoff within budget: drift lines, then the brief view; "" when none stored.
func TypedHandoffBody(sessionID, cwd string, budget int) string {
	h, p, err := LoadHandoff(sessionID)
	if err != nil || p == "" {
		return ""
	}
	body := strings.TrimSpace(strings.Join(append(Drift(h, cwd), "Session handoff ("+p+"):", h.Brief(HandoffBriefRows)), "\n"))
	if notice := "\n[handoff truncated; read " + p + "]"; len(body) > budget {
		if budget < len(notice) {
			return ""
		}
		body = strings.ToValidUTF8(body[:budget-len(notice)], "") + notice
	}
	return body
}
