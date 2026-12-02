package memory

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// buildBankIndex renders one routing line per durable entry (two-stage recall); "" when nothing is indexable.
func buildBankIndex() (string, error) {
	var sb strings.Builder
	section := func(name, prefix, unit string) error {
		entries, err := entriesWithPrefix(Path(name), prefix)
		if err != nil || len(entries) == 0 {
			return err
		}
		fmt.Fprintf(&sb, "\n## %s (%d %s)\n\n", name, len(entries), unit)
		for _, e := range entries {
			sb.WriteString("- ")
			sb.WriteString(e)
			sb.WriteString("\n")
		}
		return nil
	}
	for _, s := range [][3]string{{"decisionLog.md", "## ", "entries"}, {"sessionHistory.md", "## ", "entries"}, {"conventions.md", "- ", "items"}} {
		if err := section(s[0], s[1], s[2]); err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

// rotateSessionHistory moves entries past the cap to archive/sessionHistory-<yyyy-mm>.md, archive first.
func rotateSessionHistory(now time.Time) (int, error) {
	path := Path("sessionHistory.md")
	data, err := readFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("rotate session history: %w", err)
	}
	_, keep, overflow := sessionOverflow(string(data))
	if len(overflow) == 0 {
		return 0, nil
	}
	text, overflow := partitionDoc(ParseDoc("sessionHistory.md", data), keep)
	archive := paths.MemorySub("archive", "sessionHistory-"+now.Format("2006-01")+".md")
	if ok, err := appendUnarchived(archive, overflow); err != nil || !ok {
		return 0, err // never truncate unarchived entries
	}
	if ok, err := writeIfStill(path, data, true, []byte(text), 0o600); err != nil || !ok {
		return 0, err
	}
	return len(overflow), nil
}

// sessionOverflow counts sessionHistory entries past the cap, shared by rotateSessionHistory and `dream --dry-run`.
func sessionOverflow(body string) (header string, keep, overflow []string) {
	return sessionOverflowDoc(ParseDoc("sessionHistory.md", []byte(body)))
}

// sessionOverflowOps is the archive ops that rotate the loaded sessionHistory doc down to its cap.
func sessionOverflowOps(docs map[string]Doc) []Op {
	d := docs["sessionHistory.md"]
	if _, keep, overflow := sessionOverflowDoc(d); len(overflow) > 0 {
		return overflowOps(d, d, keep)
	}
	return nil
}

// sessionOverflowDoc is sessionOverflow on a parsed or loaded doc.
func sessionOverflowDoc(d Doc) (header string, keep, overflow []string) {
	header, entries := docBlocks(d, false)
	if len(entries) <= sessionHistoryMaxEntries {
		return header, entries, nil
	}
	order := d.oldestFirst(0, len(entries))
	// Keep the newest by Doc date/sequence, but render each group in source order.
	move := make(map[int]bool, len(entries)-sessionHistoryMaxEntries)
	for _, i := range order[:len(entries)-sessionHistoryMaxEntries] {
		move[i] = true
	}
	for i, entry := range entries {
		if move[i] {
			overflow = append(overflow, entry)
		} else {
			keep = append(keep, entry)
		}
	}
	return header, keep, overflow
}

// appendUnarchived appends the blocks archive does not already hold, so a retried rotation never duplicates them.
func appendUnarchived(archive string, blocks []string) (bool, error) {
	existing, err := os.ReadFile(archive)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if fenceOpenAtEnd(string(existing)) {
		return false, fmt.Errorf("archive %s ends inside a code fence", archive)
	}
	_, held := splitHeadingBlocks(string(existing))
	seen := make(map[string]bool, len(held))
	for _, b := range held {
		seen[b] = true
	}
	var missing []string
	for _, b := range blocks {
		if !seen[strings.TrimRight(b, "\n")] {
			missing = append(missing, b)
		}
	}
	if len(missing) == 0 {
		return true, nil
	}
	return writeIfStill(archive, existing, err == nil, []byte(appendedText(archive, string(existing), missing)), 0o600)
}

// writeIfStill writes next over path only while it holds seen; an outside edit stays, next held in state if needed.
func writeIfStill(path string, seen []byte, existed bool, next []byte, mode os.FileMode) (bool, error) {
	cur, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if (err == nil) != existed || (err == nil && !bytes.Equal(cur, seen)) {
		return false, keepSettleResult(path, cur, next)
	}
	return true, paths.AtomicWrite(path, next, mode)
}

// keepSettleResult keeps a settle step's result beside an outside edit in the held dir, unless nothing would be lost.
func keepSettleResult(path string, cur, next []byte) error {
	root := paths.MemoryStoreDir()
	rel, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = filepath.Base(path)
	}
	rel = filepath.ToSlash(rel)
	if !worthKeeping(root, rel, next, cur) {
		return nil
	}
	kept, err := heldName(rel, ".db-conflict-"+textutil.SHA256Hex(next)[:12])
	if err == nil {
		err = keepSidecar(kept, next)
	}
	if err != nil {
		return fmt.Errorf("memory settle: keep %s: %w", kept, err)
	}
	if err := paths.SyncDir(filepath.Dir(kept)); err != nil {
		return fmt.Errorf("memory settle: sync %s: %w", filepath.Dir(kept), err)
	}
	fmt.Fprintln(os.Stderr, "notice: memory settle kept an outside edit of", path, "and saved its own result as", kept)
	return nil
}

// heldMaxAge and heldMaxPerFile bound the held dir: settle removes older copies and those past the newest per file.
const (
	heldMaxAge     = 7 * 24 * time.Hour
	heldMaxPerFile = 20
)

// moveBankCopies moves kept copies an older build left in the bank into the held dir, keeping each inode.
func moveBankCopies(root string) error {
	var found []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if _, ok := KeptCopyBase(filepath.ToSlash(rel)); d.Type().IsRegular() && rerr == nil && ok {
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, rel := range found {
		err = errors.Join(err, moveBankCopy(root, rel))
	}
	return err
}

// moveBankCopy links the bank copy rel to the same name in the held dir (a unique one when taken), then drops it.
func moveBankCopy(root, rel string) error {
	src := filepath.Join(root, filepath.FromSlash(rel))
	dst, err := heldName(rel, "")
	if err != nil {
		return err
	}
	if err = os.Link(src, dst); errors.Is(err, fs.ErrExist) {
		_, err = keepUnique(src, dst)
	}
	if err != nil {
		return fmt.Errorf("memory settle: move kept copy %s to the held dir: %w", rel, err)
	}
	return os.Remove(src)
}

// pruneHeld removes expired held copies (expiredHeld), each only once every entry it holds is live or archived.
func pruneHeld(now time.Time) error {
	byFile, err := heldCopies()
	if err != nil {
		return err
	}
	f := &heldFold{now: now, live: map[string]string{}}
	if OpenBankStore != nil {
		f.store = newBankStore(true)
	}
	for rel, ps := range byFile {
		err = errors.Join(err, f.prune(rel, expiredHeld(ps, now)))
	}
	return errors.Join(err, f.flush())
}

// expiredHeld is the copies of one file older than heldMaxAge or past its newest heldMaxPerFile.
func expiredHeld(ps []string, now time.Time) []string {
	ps = slices.Clone(ps)
	ages := make(map[string]time.Time, len(ps))
	for _, p := range ps {
		ages[p] = heldTime(p, now)
	}
	slices.SortFunc(ps, func(a, b string) int { return ages[b].Compare(ages[a]) })
	var out []string
	for i, p := range ps {
		if i >= heldMaxPerFile || now.Sub(ages[p]) > heldMaxAge {
			out = append(out, p)
		}
	}
	return out
}

// heldFold archives the entries of expiring held copies that are live nowhere, then removes those copies.
type heldFold struct {
	now     time.Time
	store   BankStore // nil: no db store, so a copy expires only when its entries are in the bank file or archive/
	docs    map[string]Doc
	base    Versions
	loadErr error
	live    map[string]string // rel -> "\n"-bounded unmarked text of its db render, archives and queued entries
	ops     []Op
	after   []string // copies removed once ops commit
}

// prune removes each copy of rel that holds nothing unique and queues the unique entries of the rest.
func (f *heldFold) prune(rel string, ps []string) error {
	var err error
	for _, p := range ps {
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			err = errors.Join(err, rerr)
			continue
		}
		blocks, ok := f.unique(rel, data)
		switch {
		case ok && len(blocks) == 0:
			err = errors.Join(err, os.Remove(p))
		case ok:
			for _, b := range blocks {
				f.ops = append(f.ops, archiveText(rel, b, f.now))
			}
			f.after = append(f.after, p)
		}
	}
	return err
}

// unique is a copy's entries that are live nowhere; ok is false when it cannot be folded, so the copy stays.
func (f *heldFold) unique(rel string, data []byte) ([]string, bool) {
	cur, _ := os.ReadFile(Path(rel))
	if !slices.Contains(bankFiles, rel) {
		return nil, !worthKeeping(paths.MemoryStoreDir(), rel, data, cur) // no archive doc to fold into
	}
	if entriesHeld(rel, data, cur) {
		return nil, true
	}
	if !f.load() {
		// no db: expire the copy only when the bank file and archive/ already hold every entry; a failed load keeps it
		return nil, f.store == nil && len(f.missing(rel, data)) == 0
	}
	return f.missing(rel, data), true
}

// load reads the db docs once; false when no store is linked or it cannot load.
func (f *heldFold) load() bool {
	if f.store == nil || f.loadErr != nil {
		return false
	}
	if f.docs == nil {
		f.docs, f.base, f.loadErr = f.store.Load()
	}
	return f.loadErr == nil
}

// missing is data's entries absent, byte for byte without id markers, from rel's live text; each is queued once.
func (f *heldFold) missing(rel string, data []byte) []string {
	live := f.liveText(rel)
	d := ParseDoc(rel, data)
	var out []string
	heading := ""
	if pre := parseSide(d).pre; len(d.Entries) == 0 && pre != "" && !strings.Contains(live, "\n"+unmarked(pre)+"\n") {
		live += unmarked(pre) + "\n" // a preamble-only copy (a lost preamble) is archived, not expired with its text
		out = append(out, pre)
	}
	for _, e := range d.Entries {
		block := strings.TrimRight(e.block(), "\n")
		if e.Kind == KindHeading && d.Grammar != GrammarDated {
			heading = e.Lines[0] // a heading's own prose (Lines[1:]) is kept like any other block
			if block = strings.TrimSpace(strings.Join(e.Lines[1:], "\n")); block == "" {
				continue
			}
		}
		key := unmarked(block)
		if strings.Contains(live, "\n"+key+"\n") {
			continue
		}
		live += key + "\n"
		out = append(out, heldBlock(rel, heading, block))
	}
	f.live[rel] = live
	return out
}

// heldBlock wraps a section file's block in the section it came from, as the disk archiver writes it.
func heldBlock(rel, heading, block string) string {
	if sectionFiles[rel] && heading != "" {
		return overflowBlock(rel, heading, block)
	}
	return block
}

// liveText is rel's db render and its archive files, id markers stripped, each line "\n"-bounded.
func (f *heldFold) liveText(rel string) string {
	if t, ok := f.live[rel]; ok {
		return t
	}
	base := f.docs[rel].Render()
	if f.store == nil {
		base, _ = os.ReadFile(Path(rel))
	}
	parts := []string{"", unmarked(string(base))}
	stem := strings.TrimSuffix(rel, ".md") + "-"
	for _, p := range ownedFiles("archive") {
		if data, err := os.ReadFile(p); err == nil && strings.HasPrefix(filepath.Base(p), stem) {
			parts = append(parts, unmarked(string(data)))
		}
	}
	return strings.Join(parts, "\n") + "\n"
}

// flush commits the queued archive entries in one Batch, then removes the copies they came from.
func (f *heldFold) flush() error {
	if f.loadErr != nil {
		fmt.Fprintln(os.Stderr, "notice: memory settle kept held copies it could not fold:", f.loadErr)
	}
	if len(f.ops) == 0 {
		return nil
	}
	rs, err := f.store.Apply(GoBatch(f.ops), f.base, f.now)
	if err = withFailedOps(err, rs); err != nil {
		return fmt.Errorf("fold held copies into archive/: %w", err)
	}
	for _, p := range f.after {
		err = errors.Join(err, os.Remove(p))
	}
	return err
}

// unmarked is s without its id markers, the form held copies and live text are compared in.
func unmarked(s string) string { return idMarker().ReplaceAllString(s, "") }

// heldTime is when a held copy was kept: the keepUnique stamp ending its name, else its mtime.
func heldTime(p string, now time.Time) time.Time {
	name := filepath.Base(p)
	stamp := name[strings.LastIndexByte(name, '-')+1:]
	for cut := 1; cut <= 2 && cut < len(stamp); cut++ { // keepUnique appends a retry counter to the base-36 nanos
		if n, err := strconv.ParseInt(stamp[:len(stamp)-cut], 36, 64); err == nil {
			if t := time.Unix(0, n); t.After(now.AddDate(-10, 0, 0)) && t.Before(now.Add(time.Hour)) {
				return t
			}
		}
	}
	if fi, err := os.Stat(p); err == nil {
		return fi.ModTime()
	}
	return now
}

// lockPath serializes bank writers; the physical lock lives under state per store key, never beside the bank.
func lockPathOf() string { return filepath.Join(storeLockDir(), ".postupdate") }

// settleBank rotates sessionHistory, regenerates MEMORY.md and the catalog, and commits, under the lock.
func settleBank(now time.Time) (rotated int, err error) {
	err = withBankLock(BankLockWait, func() error {
		rotated, err = settleBankLocked(now)
		return err
	})
	return rotated, tolerateIndex(err)
}

// tolerateIndex logs a refresh that wrote MEMORY.md without every pin, the doctor row carries it, and drops only that.
func tolerateIndex(err error) error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		if errors.Is(err, errIndexProblem) {
			fmt.Fprintln(os.Stderr, "memory index:", err)
			return nil
		}
		return err
	}
	var rest []error
	for _, e := range joined.Unwrap() {
		rest = append(rest, tolerateIndex(e))
	}
	return errors.Join(rest...)
}

// settleBankLocked is settleBank for a caller already holding the bank lock; a blocked MEMORY.md refresh is its error.
func settleBankLocked(now time.Time) (rotated int, err error) {
	return settleBankWith(now, nil, "settle: "+stateKey())
}

// settleBankWith settles with extra entries folded into the catalog (an import's), committing under subject.
func settleBankWith(now time.Time, extra []string, subject string) (rotated int, err error) {
	defer func() { recordIndexProblem(err) }()
	return settleDB(now, extra, subject)
}

// settleDB settles under the held bank lock: one guard pass, file steps synced to the db, index, commit.
func settleDB(now time.Time, extra []string, subject string) (rotated int, err error) {
	edb, closeDB, err := openSettleExport()
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, closeDB()) }()
	root := paths.MemoryStoreDir()
	if err := moveBankCopies(root); err != nil {
		return 0, err
	}
	_, held, err := guardPass(edb, root) // imports outside edits first, so the file steps see them
	if err != nil {
		return 0, err
	}
	if edb != nil && len(held) == 0 {
		retireFilesTruth() // the guard imported the Markdown a files truth left behind, with no conflict kept apart
	}
	swept, rotated, err := settleFilesSkipping(now, held, storeLinked(edb))
	if err != nil {
		return rotated, err
	}
	if rotated, err = syncThenRotate(edb, held, now, swept, rotated); err != nil {
		return rotated, err
	}
	if err := pruneHeld(time.Now()); err != nil { // retention runs on the clock, not the settle stamp
		return rotated, fmt.Errorf("memory settle: prune held copies: %w", err)
	}
	rerr, err := refreshIndexFiles(now, extra)
	if err != nil {
		return rotated, err
	}
	return rotated, errors.Join(commitBanks(subject), rerr)
}

// storeLinked reports whether settle runs on the db store: an export db is open and a bank store is linked.
func storeLinked(edb ExportDB) bool { return edb != nil && OpenBankStore != nil }

// syncThenRotate imports the file steps' changes, then rotates sessionHistory on the db store when one is linked.
func syncThenRotate(edb ExportDB, held []string, now time.Time, swept []string, rotated int) (int, error) {
	if err := syncSettledDB(edb, held, now, swept); err != nil || !storeLinked(edb) {
		return rotated, err
	}
	return rotateStoreLocked(held, now)
}

// rotateStoreLocked rotates sessionHistory on the db store after the file steps were imported, so no side forks.
func rotateStoreLocked(held []string, now time.Time) (int, error) {
	if conflictsTouch(held, "sessionHistory.md", archiveRel("sessionHistory.md", now)) {
		return 0, nil
	}
	n, err := archiveStoreLocked(now, sessionOverflowOps)
	if err != nil {
		return n, fmt.Errorf("memory settle: rotate session history: %w", err)
	}
	return n, nil
}

// settleFilesSkipping runs the file steps except on paths the guard left conflicted; with storeDB, rotation runs later.
func settleFilesSkipping(now time.Time, held []string, storeDB bool) (swept []string, rotated int, err error) {
	if len(held) > 0 {
		fmt.Fprintln(os.Stderr, "notice: memory settle skipped conflicted paths:", strings.Join(held, ", "))
	}
	if !conflictsTouch(held, "sessionHistory.md", "archive/sessionHistory-"+now.Format("2006-01")+".md") { // a rotation would overwrite the kept side
		if storeDB {
			err = stampAndRevise(now)
		} else {
			rotated, err = settleDir(now)
		}
		if err != nil {
			return nil, rotated, err
		}
	}
	swept, err = sweepNotes(held)
	return swept, rotated, err
}

// syncSettledDB imports only the files settleFilesSkipping modified on disk, avoiding a second ExportGuardLocked pass.
func syncSettledDB(edb ExportDB, held []string, now time.Time, swept []string) error {
	if edb == nil {
		return nil
	}
	candidates := append([]string{"sessionHistory.md", "decisionLog.md", "conventions.md", "activeContext.md",
		"progress.md", archiveRel("sessionHistory.md", now)}, swept...)
	for name := range archiveCaps {
		candidates = append(candidates, archiveRel(name, now))
	}
	for _, p := range ownedFiles("archive") {
		if rel := "archive/" + filepath.Base(p); !slices.Contains(candidates, rel) {
			candidates = append(candidates, rel)
		}
	}
	for _, rel := range candidates {
		if !conflictsTouch(held, rel) {
			if err := syncSettledRel(edb, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncSettledRel(edb ExportDB, rel string) error {
	data, err := os.ReadFile(Path(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	last, err := edb.Rendered(rel)
	if err != nil || textutil.SHA256Hex(data) == last {
		return err
	}
	return edb.Import(rel, last)
}

// conflictsTouch reports whether a conflicted path is one of rels or a stranded hold copy of it.
func conflictsTouch(conflicts []string, rels ...string) bool {
	return slices.ContainsFunc(conflicts, func(c string) bool {
		return slices.ContainsFunc(rels, func(p string) bool { return c == p || strings.HasPrefix(c, p+holdMark) })
	})
}

// openSettleExport is the export db, or nil (file steps alone, no retire) when unlinked or, before db truth, down.
func openSettleExport() (ExportDB, func() error, error) {
	noop := func() error { return nil }
	if OpenExportDB == nil {
		return nil, noop, nil
	}
	db, closeDB, err := OpenExportDB()
	if err != nil && storedTruthNotDB() {
		fmt.Fprintln(os.Stderr, "notice: memory settle: export db unavailable, settling the files alone:", err)
		return nil, noop, nil
	}
	return db, closeDB, err
}

// guardHeldLocked runs one guard pass with the bank lock held; storeDB is false when no db store is linked.
func guardHeldLocked() (storeDB bool, held []string, err error) {
	edb, closeDB, err := openSettleExport()
	if err != nil {
		return false, nil, err
	}
	if !storeLinked(edb) {
		return false, nil, closeDB()
	}
	_, held, err = guardPass(edb, paths.MemoryStoreDir())
	return true, held, errors.Join(err, closeDB())
}

// guardPass runs the export guard without retaking the held lock, printing what it imported or kept apart.
func guardPass(db ExportDB, root string) (indexErr error, conflicts []string, err error) {
	if db == nil {
		return nil, nil, nil
	}
	rep, err := ExportGuardLocked(db, root)
	if len(rep.Imported) > 0 {
		fmt.Fprintln(os.Stderr, "notice: memory settle imported outside edits:", strings.Join(rep.Imported, ", "))
	}
	if len(rep.Conflicts) > 0 {
		fmt.Fprintln(os.Stderr, "notice: memory export conflicts (both sides kept):", strings.Join(rep.Conflicts, ", "))
	}
	if errors.Is(err, errIndexProblem) && !errors.Is(err, errExportSync) {
		return err, rep.Conflicts, nil
	}
	return nil, rep.Conflicts, err
}

// refreshIndexFiles writes catalog.md and refreshes MEMORY.md; indexErr is soft, err stops the settle.
func refreshIndexFiles(now time.Time, extra []string) (indexErr, err error) {
	if err := checkIndexFiles(); err != nil {
		return nil, err
	}
	if err := writeCatalog(now); err != nil {
		return nil, err
	}
	rep, err := refreshNativeIndex(now, false, extra)
	if err != nil && !errors.Is(err, errIndexProblem) {
		return nil, err
	}
	if rep.notable() {
		fmt.Fprintln(os.Stderr, "memory index:", rep)
	}
	return err, nil
}

// commitBanks commits every dirty path under scope (the whole store without one); Git runs with literal pathspecs.
func commitBanks(subject string, scope ...string) error {
	repo := StoreRepo()
	if !repo.exists() {
		if err := repo.Ensure(); err != nil {
			return err
		}
	}
	dirty, err := repo.status(scope...) // every dirty path is in scope, so a second status scoped to them would say the same
	if err != nil {
		return err
	}
	var rels []string
	for _, e := range dirty {
		rels = append(rels, e.path)
	}
	if len(rels) == 0 {
		return nil
	}
	_, _, err = repo.commit(rels, subject, "")
	return err
}

// fileSnapshot is a file's bytes before an append; existed is false when it was absent.
type fileSnapshot struct {
	path    string
	prev    []byte
	existed bool
	mode    os.FileMode
}

// snapshotFile records path's current bytes; an absent file is a snapshot with existed false.
func snapshotFile(path string) (fileSnapshot, error) {
	prev, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fileSnapshot{}, err
	}
	if err != nil {
		return fileSnapshot{path: path}, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{path: path, prev: prev, existed: true, mode: fi.Mode().Perm()}, nil
}

// restore puts the snapshot back: removes a file that was absent (if it now exists), else rewrites its prior bytes.
func (s fileSnapshot) restore() error {
	if !s.existed {
		if err := os.Remove(s.path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return paths.AtomicWrite(s.path, s.prev, s.mode)
}

// snapshotPaths snapshots each path before a locked write (fileSnapshot); unreadable refuses it.
func snapshotPaths(files ...string) ([]fileSnapshot, error) {
	snaps := make([]fileSnapshot, 0, len(files))
	for _, p := range files {
		s, err := snapshotFile(p)
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

// restoreSnaps restores every snapshot and joins the failures.
func restoreSnaps(snaps []fileSnapshot) error {
	var rerr error
	for _, s := range snaps {
		rerr = errors.Join(rerr, s.restore())
	}
	return rerr
}

// newestMtime is the newest mtime across dir's five typed files — the "did the update write?" probe.
func newestMtime() time.Time {
	var newest time.Time
	for _, name := range bankFiles {
		if fi, err := os.Stat(Path(name)); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest
}

// settleDir stamps IDs, strikes revised entries and rotates sessionHistory on disk (the bank with no db store).
func settleDir(now time.Time) (int, error) {
	if err := stampAndRevise(now); err != nil {
		return 0, err
	}
	return rotateSessionHistory(now)
}

// stampAndRevise stamps IDs and strikes revised entries; it wraps only the blocks it changed.
func stampAndRevise(now time.Time) error {
	_, texts, err := assignIDTexts(now)
	if err != nil {
		return err
	}
	return reviseDir(texts)
}

// catalogDescMax caps a catalog description in runes, ellipsis included.
const catalogDescMax = 160

// writeCatalog writes catalog.md: the router, then the complete native-memory catalog; it holds no input.
func writeCatalog(now time.Time) error {
	c, err := BuildCatalog(now)
	if err != nil {
		return err
	}
	return paths.AtomicWrite(filepath.Join(paths.MemoryStoreDir(), routerFile), []byte(c+nativeCatalog()), 0o644)
}

// nativeCatalog lists every native note by folder, one line each, from its front matter alone.
func nativeCatalog() string {
	var b strings.Builder
	b.WriteString(assets.MemoryNativeHeading())
	bad := 0
	rows := scanRows(noteDirs...)
	for _, d := range noteDirs {
		first := true
		for _, r := range rows {
			if !strings.HasPrefix(r.rel, d+"/") {
				continue
			}
			if first {
				b.WriteString(assets.MemoryNativeFolder(d))
				first = false
			}
			if !r.ok {
				bad++
			}
			fmt.Fprintln(&b, r.line())
		}
	}
	if bad > 0 {
		b.WriteString(assets.MemoryNativeUnparsed(bad))
	}
	return b.String()
}

// clipDesc folds whitespace to one line and clips it to catalogDescMax runes with an ellipsis.
func clipDesc(s string) string {
	return textutil.Truncate(strings.Join(strings.Fields(s), " "), catalogDescMax)
}

// storeRels maps paths to store-relative pathspecs, dropping any outside the store (an inert unresolved-store path).
func storeRels(dirs []string) []string {
	var rels []string
	for _, d := range dirs {
		if rel, err := filepath.Rel(paths.MemoryStoreDir(), d); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			rels = append(rels, filepath.ToSlash(rel))
		}
	}
	return rels
}

// commitStore commits the dirty paths under scope as one commit (none without scope); Commit refuses credentials.
func commitStore(subject string, scope ...string) error {
	if len(scope) == 0 {
		return nil
	}
	if repo := StoreRepo(); !repo.exists() {
		if _, err := os.Stat(repo.dir); err != nil {
			return nil
		}
	}
	return commitBanks(subject, scope...)
}

// NoteFolder is the store folder a top-level native note belongs in ("" keeps it at the top: typed or reserved).
func NoteFolder(name string) string {
	switch {
	case filepath.Ext(name) != ".md" || reservedNames[name]:
		return ""
	case strings.HasPrefix(strings.ToLower(name), "feedback"):
		return "feedback"
	}
	return "notes"
}

// noteDirs are the folders Claude Code's native notes are sorted into.
var noteDirs = []string{"feedback", "notes", techdebtDir}

// techdebtDir is searched and cataloged but kept out of prompt recall.
const techdebtDir = "techdebt"

// sweepNotes moves top-level native notes into feedback/ or notes/, leaving any whose target is in held.
func sweepNotes(held []string) ([]string, error) {
	dir := paths.MemoryStoreDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var swept []string
	for _, e := range ents {
		folder := NoteFolder(e.Name())
		if e.IsDir() || folder == "" {
			continue
		}
		rel := folder + "/" + e.Name()
		to := filepath.Join(dir, folder, e.Name())
		if conflictsTouch(held, rel) {
			continue // the target is conflicted: a rename would be imported over the db row
		}
		if _, err := os.Stat(to); err == nil {
			continue // a same-named note already lives in the folder: leave the stray for a person to merge
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return swept, err
		}
		if err := os.Rename(filepath.Join(dir, e.Name()), to); err != nil {
			return swept, err
		}
		swept = append(swept, rel)
	}
	return swept, nil
}
