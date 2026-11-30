package memory

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// ExportDB is the db side of the export guard; the shadow package implements it over the shadow store.
type ExportDB interface {
	Walk() ([]string, error)             // in-scope files on disk under the store root, slash rel paths
	Paths() ([]string, error)            // docs rows
	Render(rel string) ([]byte, error)   // shadow renderShadowDoc
	Rendered(rel string) (string, error) // sum of bytes last rendered/imported for rel, "" if never
	Import(rel, wantSum string) error    // parse file into rows if the db render still has wantSum ("": no doc), else ErrExportStale
	MarkRendered(rel, sum string) error
	RecordConflict(rel, kind string) error // lists rel in the db conflicts table for `memory shadow --conflicts`
}

// exportStore is the export db's convergence side; a db without it keeps both-changed sides as held copies.
type exportStore interface {
	RenderedBytes(rel string) ([]byte, error) // the bytes last rendered or imported for rel; nil when not stored
	ResolveConflicts(rel string) error        // resolves rel's open export conflicts once its two sides agree
	Archive(ops []Op, now time.Time) error    // applies Go's archive ops (archiveText) in one transaction
}

// exportStamper is an export db that keeps each file's last-seen "size:mtime_ns"; diskChanged skips a matching file.
type exportStamper interface {
	Stamp(rel string) (string, error)
}

// ErrExportStale is Import's refusal: the db changed since the guard rendered it.
var ErrExportStale = errors.New("memory: export import: db changed since the check")

// exportAfterAside is a test hook run once dest is moved aside.
var exportAfterAside func(dest string)

// exportAfterHoldLink is a test hook run once dest is linked to its hold, before dest is dropped.
var exportAfterHoldLink func(dest string)

// exportBeforeSwap is a test hook run after the guard's last check and before the file swap.
var exportBeforeSwap func(dest string)

// ExportReport lists paths written to disk, imported to db, or skipped as conflicts.
type ExportReport struct {
	Written, Imported, Conflicts []string
	dirs                         map[string]bool // directories whose names the guard changed, synced before it returns
}

// errExportSync marks a failed directory fsync, which is never tolerated like an index problem.
var errExportSync = errors.New("memory: export guard sync dirs")

// exportSyncDir is a test seam over paths.SyncDir.
var exportSyncDir = paths.SyncDir

func (r *ExportReport) touch(dest string) {
	if r.dirs == nil {
		r.dirs = map[string]bool{}
	}
	r.dirs[filepath.Dir(dest)] = true
}

// syncTouched fsyncs each touched directory and its parents up to root, which may hold a directory the guard created.
func (r *ExportReport) syncTouched(root string) error {
	done := map[string]bool{}
	var err error
	for d := range r.dirs {
		for ; !done[d]; d = filepath.Dir(d) {
			done[d] = true
			if _, serr := os.Stat(d); errors.Is(serr, fs.ErrNotExist) {
				break // nothing was created there, so nothing to make durable
			}
			err = errors.Join(err, exportSyncDir(d))
			if d == filepath.Clean(root) || !strings.HasPrefix(d, filepath.Clean(root)+string(filepath.Separator)) {
				break
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errExportSync, err)
	}
	return nil
}

// OpenExportDB opens the export db; the shadow package sets it in init, nil until then.
var OpenExportDB func() (ExportDB, func() error, error)

// ExportGuardLocked reconciles root's Markdown files with db and refreshes MEMORY.md; the caller holds the bank lock.
func ExportGuardLocked(db ExportDB, root string) (ExportReport, error) {
	var rep ExportReport
	walked, err := db.Walk()
	if err != nil {
		return rep, fmt.Errorf("memory: export guard walk: %w", err)
	}
	dbPaths, err := db.Paths()
	if err != nil {
		return rep, fmt.Errorf("memory: export guard paths: %w", err)
	}
	inDB := make(map[string]bool, len(dbPaths))
	for _, p := range dbPaths {
		inDB[p] = true
	}
	err = guardEach(db, root, unionSorted(walked, dbPaths), inDB, &rep)
	if err == nil {
		_, err = refreshNativeIndex(time.Now(), false, nil)
	}
	rep.touch(filepath.Join(root, routerFile)) // the index refresh renames files in root
	rep.touch(asidePath())                     // and keeps the previous MEMORY.md in the state dir
	if serr := rep.syncTouched(root); serr != nil {
		return rep, serr // alone, so no index-problem filter upstream can swallow it
	}
	return rep, err
}

func guardEach(db ExportDB, root string, rels []string, inDB map[string]bool, rep *ExportReport) error {
	holds, err := listHolds()
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := sweepHolds(db, filepath.Join(root, filepath.FromSlash(rel)), rel, holds[rel], rep); err != nil {
			return err
		}
		if err := guardOne(db, root, rel, inDB[rel], rep); err != nil {
			return err
		}
	}
	return nil
}

func guardOne(db ExportDB, root, rel string, inDB bool, rep *ExportReport) error {
	dest := filepath.Join(root, filepath.FromSlash(rel))
	disk, err := os.ReadFile(dest)
	diskOK := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("memory: export guard read %s: %w", rel, err)
	}
	if !inDB {
		if !diskOK {
			return nil
		}
		return importExport(db, dest, rel, "", nil, rep)
	}
	last, err := db.Rendered(rel)
	if err != nil {
		return fmt.Errorf("memory: export guard rendered %s: %w", rel, err)
	}
	dbb, err := db.Render(rel)
	if err != nil {
		return fmt.Errorf("memory: export guard render %s: %w", rel, err)
	}
	dbbSum := textutil.SHA256Hex(dbb)
	if !diskOK {
		if last != "" {
			return conflictKeep(db, dest, rel, rel, "deleted-outside", dbb, rep)
		}
		return writeExport(db, rel, dest, "", dbb, dbbSum, rep)
	}
	if bytes.Equal(disk, dbb) {
		return markAgreed(db, rel, last, dbbSum)
	}
	if textutil.SHA256Hex(disk) == last {
		return writeExport(db, rel, dest, last, dbb, dbbSum, rep)
	}
	if dbbSum == last {
		return importExport(db, dest, rel, dbbSum, dbb, rep)
	}
	return bothChanged(db, dest, rel, last, disk, dbb, rep)
}

// markAgreed records disk and db holding the same bytes sum and resolves rel's open conflicts.
func markAgreed(db ExportDB, rel, last, sum string) error {
	if last != sum {
		if err := db.MarkRendered(rel, sum); err != nil {
			return err
		}
	}
	return resolveAgreed(db, rel)
}

// resolveAgreed marks rel's open export conflicts resolved: its two sides agree again.
func resolveAgreed(db ExportDB, rel string) error {
	es, ok := db.(exportStore)
	if !ok {
		return nil
	}
	if err := es.ResolveConflicts(rel); err != nil {
		return fmt.Errorf("memory: export guard resolve %s: %w", rel, err)
	}
	return nil
}

// bothChanged converges a file both sides changed (section files keep disk, logs merge by entry; losers archive).
func bothChanged(db ExportDB, dest, rel, last string, disk, dbb []byte, rep *ExportReport) error {
	if es, ok := db.(exportStore); ok && sectionFiles[rel] { // disk wins; the db entries it lacks go to archive/
		if err := archiveBlocks(es, rel, diskLacks(rel, disk, dbb), time.Now()); err != nil {
			return err
		}
		return importExport(db, dest, rel, textutil.SHA256Hex(dbb), dbb, rep)
	}
	merged, lost, ok := mergeSides(rel, mergeBase(db, dest, rel, last), disk, dbb)
	if !ok {
		return conflictKeep(db, dest, rel, rel, "both-changed", dbb, rep)
	}
	if err := keepLosers(db, dest, rel, lost, rep); err != nil {
		return err
	}
	if !bytes.Equal(merged, disk) {
		placed, stranded, err := placeFile(dest, rel, textutil.SHA256Hex(disk), merged, rep)
		if stranded != "" {
			return conflictKeep(db, dest, rel, rel+strandedSuffix(stranded, rel), "stranded-outside-copy", dbb, rep)
		}
		if err != nil || !placed {
			return err // an edit landed meanwhile: the db is untouched, so the next pass merges again
		}
	}
	return importExport(db, dest, rel, textutil.SHA256Hex(dbb), dbb, rep)
}

// diskLacks is the archive text of the db section entries the disk file lacks, keyed as entryKeys keys them.
func diskLacks(rel string, disk, dbb []byte) []string {
	onDisk := map[string]bool{}
	for _, k := range entryKeys(ParseDoc(rel, disk)) {
		onDisk[k] = true
	}
	d := ParseDoc(rel, dbb)
	keys := entryKeys(d)
	return groupLosers(rel, d, func(i int) bool { return !onDisk[keys[i]] })
}

// mergeBase is the bytes rel last rendered: the db's stored copy when its sum is last, else a recent git version.
func mergeBase(db ExportDB, dest, rel, last string) []byte {
	if es, ok := db.(exportStore); ok && last != "" {
		if b, err := es.RenderedBytes(rel); err == nil && b != nil && textutil.SHA256Hex(b) == last {
			return b
		}
	}
	return historyVersion(storeRootOf(dest, rel), rel, last)
}

// archiveTarget is db as an archiver when rel's bank file has an archive doc other than rel itself.
func archiveTarget(db ExportDB, rel string, now time.Time) (exportStore, bool) {
	es, ok := db.(exportStore)
	owner := archiveOwner(rel)
	return es, ok && slices.Contains(bankFiles, owner) && archiveRel(owner, now) != rel
}

func lossBodies(ls []mergeLoss) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.body
	}
	return out
}

// keepLosers archives the db entry bodies a merge passed over; preamble losses and the no-archive fallback are held.
func keepLosers(db ExportDB, dest, rel string, lost []mergeLoss, rep *ExportReport) error {
	if len(lost) == 0 {
		return nil
	}
	now := time.Now()
	var entries []mergeLoss
	for _, l := range lost {
		if !l.preamble {
			entries = append(entries, l)
			continue
		}
		if err := conflictKeep(db, dest, rel, rel+"#"+l.ref, "both-changed", []byte(l.body+"\n"), rep); err != nil {
			return err
		}
	}
	if len(entries) == 0 {
		return nil
	}
	if es, ok := archiveTarget(db, rel, now); ok {
		return archiveBlocks(es, rel, lossBodies(entries), now)
	}
	dbb, err := db.Render(rel) // still the side the merge read: nothing wrote the db since
	if err != nil {
		return fmt.Errorf("memory: export guard render %s: %w", rel, err)
	}
	return conflictKeep(db, dest, rel, rel+"#"+entries[0].ref, "both-changed", dbb, rep) // one whole-file copy holds every loser
}

// archiveBlocks appends blocks, bytes unchanged, to the month archive doc of rel's bank file; repeats are no-ops.
func archiveBlocks(es exportStore, rel string, blocks []string, now time.Time) error {
	if len(blocks) == 0 {
		return nil
	}
	name := archiveOwner(rel)
	ops := make([]Op, 0, len(blocks))
	for _, b := range blocks {
		ops = append(ops, archiveText(name, b, now))
	}
	if err := es.Archive(ops, now); err != nil {
		return fmt.Errorf("memory: export guard archive %s: %w", rel, err)
	}
	return nil
}

// archiveOwner is the bank file whose archive takes rel's lost entries: rel, or an archive file's source.
func archiveOwner(rel string) string {
	if src, ok := ArchiveSource(path.Base(rel)); ok && strings.HasPrefix(rel, "archive/") {
		return src + ".md"
	}
	return rel
}

// groupLosers is the archive text of d's entries that missing picks: a log entry alone, section bullets per heading.
func groupLosers(rel string, d Doc, missing func(i int) bool) []string {
	var out []string
	if d.Grammar != GrammarSections {
		for i, e := range d.Entries {
			if text := strings.TrimRight(e.block(), "\n"); text != "" && missing(i) {
				out = append(out, text)
			}
		}
		return out
	}
	return sectionGroups(rel, d, missing)
}

// sectionGroups is the archive blocks of a section doc's picked entries, bullets grouped under their headings.
func sectionGroups(rel string, d Doc, missing func(i int) bool) []string {
	var out, heads []string
	groups := map[string][]string{}
	head := "## (no section)"
	for i, e := range d.Entries {
		text := strings.TrimRight(e.block(), "\n")
		if e.Kind == KindHeading { // the heading line labels its group; only text under it is archived
			head, text = e.Lines[0], strings.TrimSpace(strings.Join(e.Lines[1:], "\n"))
		}
		if text == "" || !missing(i) {
			continue
		}
		if _, seen := groups[head]; !seen {
			heads = append(heads, head)
		}
		groups[head] = append(groups[head], text)
	}
	for _, h := range heads {
		out = append(out, sectionBlock(rel, h, strings.Join(groups[h], "\n")))
	}
	return out
}

// sectionBlock is one archived section block: a bank file's names its source, an archive's heading already does.
func sectionBlock(rel, head, text string) string {
	if sectionFiles[rel] {
		return overflowBlock(rel, head, text)
	}
	return head + "\n" + text
}

// FoldHeld archives each entry of kept copy data, of bank or archive file rel, that live reports absent.
func FoldHeld(db ExportDB, rel string, data []byte, live func(block string) bool, now time.Time) (int, error) {
	es, ok := db.(exportStore)
	if !ok {
		return 0, errors.New("memory: export db cannot archive")
	}
	d := ParseDoc(rel, data)
	blocks := groupLosers(rel, d, func(i int) bool { return !live(d.Entries[i].block()) })
	return len(blocks), archiveBlocks(es, rel, blocks, now)
}

// HeldDir is the state folder for the guard's kept copies, mirroring bank-relative paths; never inside the bank.
func HeldDir() string {
	d := filepath.Join(paths.MemoryStateDir(), "held")
	_ = os.MkdirAll(d, 0o700)
	return d
}

// heldName is the held-dir name for a kept copy of bank file rel with suffix, its parent folder created.
func heldName(rel, suffix string) (string, error) {
	name := filepath.Join(HeldDir(), filepath.FromSlash(rel)) + suffix
	return name, os.MkdirAll(filepath.Dir(name), 0o700)
}

// storeRootOf is the store root dest sits in as rel.
func storeRootOf(dest, rel string) string {
	return filepath.Clean(strings.TrimSuffix(dest, filepath.FromSlash(rel)))
}

// conflictKeep keeps the db side in the held dir and records the conflict under doc, unless nothing would be lost.
func conflictKeep(db ExportDB, dest, rel, doc, kind string, dbb []byte, rep *ExportReport) error {
	cur, _ := os.ReadFile(dest) // the bank file as it stands after the write; absent reads as nil
	if !worthKeeping(storeRootOf(dest, rel), rel, dbb, cur) {
		if kind == "deleted-outside" { // the deletion itself is unsettled, so it stays listed with no copy
			return conflict(db, doc, kind, rep)
		}
		return nil
	}
	name, err := heldName(rel, ".db-conflict-"+textutil.SHA256Hex(dbb)[:12])
	if err == nil {
		err = keepSidecar(name, dbb)
	}
	if err != nil {
		return fmt.Errorf("memory: export guard keep db side of %s: %w", rel, err)
	}
	rep.touch(name)
	rep.touch(HeldDir())
	return conflict(db, doc, kind, rep)
}

// keepSidecar writes data at name only when absent or already equal; an edited sidecar gets a new unique name.
func keepSidecar(name string, data []byte) error {
	tmp, err := writeTemp(name, data)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	err = os.Link(tmp, name)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, lerr := os.Lstat(name); lerr == nil && fi.Mode().IsRegular() {
		if cur, rerr := os.ReadFile(name); rerr == nil && bytes.Equal(cur, data) {
			return nil
		}
	}
	_, err = keepUnique(tmp, name)
	return err
}

func conflict(db ExportDB, rel, kind string, rep *ExportReport) error {
	rep.Conflicts = append(rep.Conflicts, rel)
	if err := db.RecordConflict(rel, kind); err != nil {
		return fmt.Errorf("memory: export guard conflict %s: %w", rel, err)
	}
	return nil
}

func importExport(db ExportDB, dest, rel, want string, dbb []byte, rep *ExportReport) error {
	err := db.Import(rel, want)
	if errors.Is(err, ErrExportStale) {
		cur, rerr := db.Render(rel)
		if rerr != nil {
			return fmt.Errorf("memory: export guard render %s: %w", rel, rerr)
		}
		return conflictKeep(db, dest, rel, rel, "changed-during-export", cur, rep)
	}
	if err != nil {
		return fmt.Errorf("memory: export guard import %s: %w", rel, err)
	}
	rep.Imported = append(rep.Imported, rel)
	return resolveAgreed(db, rel)
}

func writeExport(db ExportDB, rel, dest, seen string, data []byte, sum string, rep *ExportReport) error {
	placed, stranded, err := placeFile(dest, rel, seen, data, rep)
	if stranded != "" {
		return conflictKeep(db, dest, rel, rel+strandedSuffix(stranded, rel), "stranded-outside-copy", data, rep)
	}
	if err != nil {
		return err
	}
	if !placed {
		return conflictKeep(db, dest, rel, rel, "changed-during-export", data, rep)
	}
	if err := db.MarkRendered(rel, sum); err != nil {
		return fmt.Errorf("memory: export guard mark %s: %w", rel, err)
	}
	rep.Written = append(rep.Written, rel)
	return resolveAgreed(db, rel)
}

// placeFile swaps data in at dest while dest still holds seen; placed is false when an outside edit got there first.
func placeFile(dest, rel, seen string, data []byte, rep *ExportReport) (placed bool, stranded string, err error) {
	rep.touch(dest)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return false, "", fmt.Errorf("memory: export guard mkdir %s: %w", rel, err)
	}
	same, err := unchanged(dest, seen)
	if err != nil {
		return false, "", fmt.Errorf("memory: export guard reread %s: %w", rel, err)
	}
	if !same {
		return false, "", nil
	}
	hold := ""
	if seen != "" {
		if hold, err = heldName(rel, holdMark+seen[:12]); err != nil {
			return false, "", fmt.Errorf("memory: export guard held dir %s: %w", rel, err)
		}
		rep.touch(hold)
	}
	swapped, kept, err := swapIn(dest, hold, data, seen)
	if !swapped && kept != "" {
		return false, kept, nil
	}
	if err != nil {
		return false, "", fmt.Errorf("memory: export guard write %s: %w", rel, err)
	}
	if kept != "" {
		return true, "", dropNeedlessHold(dest, rel, kept, data)
	}
	return swapped, "", nil
}

// dropNeedlessHold removes a fresh hold whose bytes git or the new file already has: it would only fill the held dir.
func dropNeedlessHold(dest, rel, hold string, data []byte) error {
	old, err := os.ReadFile(hold)
	if err != nil || worthKeeping(storeRootOf(dest, rel), rel, old, data) {
		return nil // an unreadable hold stays for the sweep, which reports it
	}
	if err := os.Remove(hold); err != nil {
		return fmt.Errorf("memory: export guard drop hold %s: %w", hold, err)
	}
	return nil
}

// strandedSuffix is a stranded hold's name past its bank file's held path, which conflictsTouch matches.
func strandedSuffix(stranded, rel string) string {
	return strings.TrimPrefix(stranded, filepath.Join(HeldDir(), filepath.FromSlash(rel)))
}

// swapIn moves dest aside to a hold from holdBase, then links data in; kept is the hold left, stranded if !swapped.
func swapIn(dest, holdBase string, data []byte, seen string) (swapped bool, kept string, err error) {
	tmp, err := writeTemp(dest, data)
	if err != nil {
		return false, "", err
	}
	defer func() { _ = os.Remove(tmp) }()
	if exportBeforeSwap != nil {
		exportBeforeSwap(dest)
	}
	if seen == "" {
		ok, err := linkIn(tmp, dest)
		return ok, "", err
	}
	hold, moved, err := holdAside(dest, holdBase)
	if !moved {
		return false, "", err
	}
	cur, err := os.ReadFile(hold)
	if err != nil || textutil.SHA256Hex(cur) != seen {
		if lerr := linkBack(hold, dest); lerr != nil {
			return false, hold, err
		}
		return false, "", err
	}
	ok, err := linkIn(tmp, dest)
	if !ok {
		_ = linkBack(hold, dest) // fails when a newer outside file owns dest; hold keeps only the seen bytes
		return false, "", err
	}
	return true, hold, nil
}

// holdAside hard-links dest to a fresh hold name from base, then drops dest unless a newer file took its place.
func holdAside(dest, base string) (hold string, moved bool, err error) {
	hold, err = keepUnique(dest, base)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if exportAfterHoldLink != nil {
		exportAfterHoldLink(dest)
	}
	a, aerr := os.Lstat(dest)
	b, berr := os.Lstat(hold)
	if aerr != nil || berr != nil || !os.SameFile(a, b) {
		return hold, false, nil // dest was replaced meanwhile: the newer file stays, the hold keeps the old inode
	}
	if err := os.Remove(dest); err != nil {
		return hold, false, err
	}
	if exportAfterAside != nil {
		exportAfterAside(dest)
	}
	return hold, true, nil
}

const holdMark = ".export-old-"

// keptCopyRE matches the basenames of the copies the guard keeps in the held dir.
var keptCopyRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(.+)\.(?:outside-[0-9a-f]{12}-[0-9a-z]+|export-old-[0-9a-f]{12}-[0-9a-z]+|db-conflict-[0-9a-f]{12}(?:-[0-9a-z]+)?)$`)
})

// KeptCopyBase is the file a kept copy belongs to; ok is false unless the basename is exactly a kept-copy name.
func KeptCopyBase(rel string) (string, bool) {
	m := keptCopyRE().FindStringSubmatch(path.Base(rel))
	if m == nil {
		return rel, false
	}
	return path.Join(path.Dir(rel), m[1]), true
}

// heldCopies lists the held dir once, mapping each bank rel to its kept copies' paths.
func heldCopies() (map[string][]string, error) {
	root := HeldDir()
	out := map[string][]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if base, ok := KeptCopyBase(filepath.ToSlash(rel)); ok && err == nil {
			out[base] = append(out[base], p)
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("memory: export guard list held copies: %w", err)
	}
	return out, nil
}

// listHolds is heldCopies narrowed to the swap holds sweepHolds watches.
func listHolds() (map[string][]string, error) {
	all, err := heldCopies()
	for rel, ps := range all {
		prefix := path.Base(rel) + holdMark
		all[rel] = slices.DeleteFunc(ps, func(p string) bool { return !strings.HasPrefix(filepath.Base(p), prefix) })
	}
	return all, err
}

// sweepHolds checks dest's holds: an old-descriptor write is merged into dest when it can be, else kept and listed.
func sweepHolds(db ExportDB, dest, rel string, holds []string, rep *ExportReport) error {
	prefix := filepath.Base(dest) + holdMark
	for _, h := range holds {
		want, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(h), prefix), "-")
		cur, err := os.ReadFile(h)
		if err != nil {
			return fmt.Errorf("memory: export guard read held copy %s: %w", h, err)
		}
		if strings.HasPrefix(textutil.SHA256Hex(cur), want) {
			continue
		}
		if err := releaseHold(db, dest, rel, h, want, cur, rep); err != nil {
			return err
		}
	}
	return nil
}

// releaseHold folds a written hold into dest, else keeps it as an outside copy when needed; then drops the hold.
func releaseHold(db ExportDB, dest, rel, h, want string, cur []byte, rep *ExportReport) error {
	root := storeRootOf(dest, rel)
	disk, rerr := os.ReadFile(dest)
	folded := false
	if rerr == nil {
		var err error
		if folded, err = foldHold(dest, rel, historyVersion(root, rel, want), disk, cur, rep); err != nil {
			return err
		}
	}
	if folded || !worthKeeping(root, rel, cur, disk) {
		return removeHold(h)
	}
	kept, err := heldName(rel, ".outside-"+textutil.SHA256Hex(cur)[:12])
	if err == nil {
		_, err = keepUnique(h, kept)
	}
	if err != nil {
		return fmt.Errorf("memory: export guard keep outside write %s: %w", h, err)
	}
	rep.touch(h)
	if err := removeHold(h); err != nil { // the inode lives on under its kept name
		return err
	}
	return conflict(db, rel, "changed-during-export", rep)
}

// foldHold merges the held write cur into dest's current bytes disk; folded means dest then holds all of cur.
func foldHold(dest, rel string, base, disk, cur []byte, rep *ExportReport) (folded bool, err error) {
	merged, lost, ok := mergeSides(rel, base, disk, cur)
	if !ok || len(lost) > 0 { // an edit both made stays in the hold, kept as an outside copy
		return false, nil
	}
	if bytes.Equal(merged, disk) {
		return true, nil
	}
	placed, stranded, err := placeFile(dest, rel, textutil.SHA256Hex(disk), merged, rep)
	return err == nil && placed && stranded == "", err
}

func removeHold(h string) error {
	if err := os.Remove(h); err != nil {
		return fmt.Errorf("memory: export guard release hold %s: %w", h, err)
	}
	return nil
}

// keepUnique hard-links src to a fresh name starting with base; it never replaces an existing file.
func keepUnique(src, base string) (string, error) {
	for i := 0; ; i++ {
		name := base + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.Itoa(i)
		err := os.Link(src, name)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
}

// linkBack returns the held outside copy to dest unless a newer file already owns it, in which case hold is kept.
func linkBack(hold, dest string) error {
	if err := os.Link(hold, dest); err != nil {
		return err
	}
	return os.Remove(hold)
}

// linkIn publishes tmp as dest only when dest is absent.
func linkIn(tmp, dest string) (bool, error) {
	err := os.Link(tmp, dest)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

func writeTemp(dest string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(dest), ".export-*")
	if err != nil {
		return "", err
	}
	_, werr := f.Write(data)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(f.Name())
	}
	return f.Name(), werr
}

// unchanged: dest holds seen's bytes and kept its stat.
func unchanged(dest, seen string) (bool, error) {
	fi1, err := os.Stat(dest)
	if errors.Is(err, fs.ErrNotExist) {
		_, err2 := os.Stat(dest)
		return seen == "" && errors.Is(err2, fs.ErrNotExist), nil
	}
	if err != nil {
		return false, err
	}
	cur, err := os.ReadFile(dest)
	if err != nil || textutil.SHA256Hex(cur) != seen {
		return false, err
	}
	fi2, err := os.Stat(dest)
	if err != nil {
		return false, nil
	}
	return os.SameFile(fi1, fi2) && fi1.Size() == fi2.Size() && fi1.ModTime().Equal(fi2.ModTime()), nil
}

func unionSorted(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, s := range append(slices.Clone(a), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// sha256Hex stays only for bank_settle.go; new code calls textutil.SHA256Hex.
var sha256Hex = textutil.SHA256Hex

// worthKeeping is false when a copy would save nothing: its bytes are in the store's git history, or cur holds it all.
func worthKeeping(root, rel string, data, cur []byte) bool {
	return !entriesHeld(rel, data, cur) && !inHistory(root, rel, data)
}

// entriesHeld reports whether cur has data's preamble and every one of its entries, by id (by text when unstamped).
func entriesHeld(rel string, data, cur []byte) bool {
	if cur == nil {
		return false
	}
	d, c := parseSide(ParseDoc(rel, data)), parseSide(ParseDoc(rel, cur))
	if d.pre != c.pre {
		return false
	}
	for _, k := range d.keys {
		if e, ok := c.ents[k]; !ok || e.body != d.ents[k].body {
			return false
		}
	}
	return true
}

// historyMemo maps root and rel to the refs stamp and blob ids of its last `git log`; unchanged refs mean one history.
var historyMemo sync.Map

type historyEntry struct {
	stamp string
	ids   []string
}

// refsStamp fingerprints what `log --all` walks from, each ref file by size and mtime; "" when unreadable.
func refsStamp(gitDir string) string {
	var b []byte
	for _, name := range []string{"HEAD", "packed-refs", "shallow", "refs", "reftable"} {
		err := filepath.WalkDir(filepath.Join(gitDir, name), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			fi, err := d.Info()
			if err == nil {
				b = strconv.AppendInt(append(strconv.AppendInt(append(append(b, p...), ':'), fi.Size(), 10), ':'), fi.ModTime().UnixNano(), 36)
				b = append(b, ';')
			}
			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ""
		}
	}
	return string(b)
}

// historyBlobs lists the blob ids rel had in the store's git history, newest first; none without a repo.
func historyBlobs(root, rel string) []string {
	repo := storeRepo{dir: root}
	if !repo.exists() {
		return nil
	}
	key, stamp := root+"\x00"+rel, refsStamp(filepath.Join(root, ".git"))
	if v, ok := historyMemo.Load(key); ok && stamp != "" && v.(historyEntry).stamp == stamp {
		return v.(historyEntry).ids
	}
	out, err := repo.run("log", "--all", "--format=", "--raw", "--no-abbrev", "--", rel)
	if err != nil {
		return nil
	}
	ids := rawBlobIDs(out)
	if stamp != "" && stamp == refsStamp(filepath.Join(root, ".git")) { // refs held still across the log
		historyMemo.Store(key, historyEntry{stamp, ids})
	}
	return ids
}

// rawBlobIDs collects the distinct nonzero blob ids of `log --raw` output in order.
func rawBlobIDs(out string) []string {
	var ids []string
	for _, ln := range splitLines(out) {
		f := strings.Fields(ln)
		if len(f) < 5 || !strings.HasPrefix(f[0], ":") {
			continue
		}
		for _, id := range f[2:4] {
			if strings.Trim(id, "0") != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// inHistory reports whether data is byte for byte a version of rel in the store's git history.
func inHistory(root, rel string, data []byte) bool {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return slices.Contains(historyBlobs(root, rel), hex.EncodeToString(h.Sum(nil)))
}

// historyMax bounds the versions historyVersion reads back.
const historyMax = 8

// historyVersion is the newest of rel's recent git versions whose sha256 starts with sum, or nil: the merge base.
func historyVersion(root, rel, sum string) []byte {
	if sum == "" {
		return nil
	}
	gitDir := filepath.Join(root, ".git")
	for i, id := range historyBlobs(root, rel) {
		if i == historyMax {
			break
		}
		if s, ok := blobSums.Load(id); ok && !strings.HasPrefix(s.(string), sum) {
			continue // a blob id names fixed bytes, so a known mismatch needs no read
		}
		out, err := proc.GitRawTimeout(root, "-C", root, "--git-dir="+gitDir, "cat-file", "blob", id)
		if err != nil {
			continue
		}
		s := textutil.SHA256Hex([]byte(out))
		blobSums.Store(id, s)
		if strings.HasPrefix(s, sum) {
			return []byte(out)
		}
	}
	return nil
}

// blobSums maps a git blob id to its bytes' sha256, which never changes.
var blobSums sync.Map

// Mergeable reports a top-level or archived id-keyed log the grammar orders newest-first or appended.
func Mergeable(rel string) bool {
	g := grammarOf(rel)
	top := !strings.Contains(rel, "/") || strings.HasPrefix(rel, "archive/")
	return top && (g == GrammarDated || g == GrammarBullets)
}

// mergeEntry is a merge side entry: text without trailing blank lines, how many it had, whether it ended the file.
type mergeEntry struct {
	body string
	tail int
	last bool
}

// mergeSide is one version of a log: its preamble, its entry keys in order ("id:" or "text:"), and the entries.
type mergeSide struct {
	doc  Doc
	pre  string
	keys []string
	ents map[string]mergeEntry
}

// mergeLoss is an other-side body the merge passed over (an edit both sides made, or a preamble) and its ref.
type mergeLoss struct {
	ref, body string
	preamble  bool // a preamble is held as a copy: it is header text, not an entry
}

func parseSide(d Doc) mergeSide {
	s := mergeSide{doc: d, ents: map[string]mergeEntry{}}
	s.pre = strings.TrimRight(strings.Join(slices.Concat(d.Front, []string{d.Header}, d.Hidden), "\n"), "\n")
	for i, e := range d.Entries {
		n := len(e.Lines)
		for n > 1 && e.Lines[n-1] == "" {
			n--
		}
		body := strings.Join(e.Lines[:n], "\n")
		k := "text:" + body
		if e.ID != "" {
			k = "id:" + e.ID
		}
		k, repeat := s.slot(k, body)
		if repeat {
			continue
		}
		s.keys = append(s.keys, k)
		s.ents[k] = mergeEntry{body: body, tail: len(e.Lines) - n, last: i == len(d.Entries)-1}
	}
	return s
}

// slot is the key for body under k: a byte-identical repeat collapses into it, a differing one gets "k\x00<n>".
func (s mergeSide) slot(k, body string) (string, bool) {
	for n, key := 2, k; ; n, key = n+1, k+"\x00"+strconv.Itoa(n) {
		e, seen := s.ents[key]
		if !seen {
			return key, false
		}
		if e.body == body {
			return key, true
		}
	}
}

// mergeSides unions a log's entries from file and other in file's order; lost is other's side of a two-sided edit.
func mergeSides(rel string, base, file, other []byte) (merged []byte, lost []mergeLoss, ok bool) {
	if !Mergeable(rel) {
		return nil, nil, false
	}
	f, o := parseSide(ParseDoc(rel, file)), parseSide(ParseDoc(rel, other))
	b := mergeSide{ents: map[string]mergeEntry{}, pre: "\x00"} // no base: nothing is known deleted or unedited
	if base != nil {
		b = parseSide(ParseDoc(rel, base))
	}
	pre, preLost := mergePre(f, o, b)
	if preLost != "" {
		lost = append(lost, mergeLoss{ref: "preamble", body: preLost, preamble: true})
	}
	var out []mergeEntry
	for _, k := range mergeOrder(f, o) {
		e, keep, loser := resolveEntry(k, f, o, b)
		if loser != "" {
			lost = append(lost, mergeLoss{ref: keyRef(k, loser), body: loser})
		}
		if keep {
			out = append(out, e)
		}
	}
	return renderMerged(pre, out, f, o), lost, true
}

// keyRef names merge key k's entry: its id, else the contentRef of body.
func keyRef(k, body string) string {
	if id, ok := strings.CutPrefix(k, "id:"); ok {
		id, _, _ = strings.Cut(id, "\x00")
		return id
	}
	return contentRef(body)
}

// mergePre picks the preamble: file's, or other's when only other changed it from base; lost is other's when both did.
func mergePre(f, o, b mergeSide) (Doc, string) {
	switch {
	case f.pre == o.pre || o.pre == b.pre:
		return f.doc, ""
	case f.pre == b.pre:
		return o.doc, ""
	}
	return f.doc, o.pre
}

// holds reports whether the side has key k with exactly this body.
func (s mergeSide) holds(k, body string) bool {
	e, ok := s.ents[k]
	return ok && e.body == body
}

// resolveEntry picks key k's entry three ways against base b; lost is other's body when both sides changed it.
func resolveEntry(k string, f, o, b mergeSide) (e mergeEntry, keep bool, lost string) {
	fe, inF := f.ents[k]
	oe, inO := o.ents[k]
	fSame, oSame := inF && b.holds(k, fe.body), inO && b.holds(k, oe.body) // the side left it as base had it
	if inF && inO {
		return resolveBoth(fe, oe, fSame, oSame)
	}
	if _, inB := b.ents[k]; !inB { // one side added it
		if inF {
			return fe, true, ""
		}
		return oe, true, ""
	}
	if inF { // other dropped it: an edit on the file's side outlives the drop
		return fe, !fSame, ""
	}
	if oSame {
		return mergeEntry{}, false, ""
	}
	return mergeEntry{}, false, oe.body // the file dropped what other edited
}

// resolveBoth picks between two present sides: the file's edit stays in place when both edited it.
func resolveBoth(fe, oe mergeEntry, fSame, oSame bool) (mergeEntry, bool, string) {
	switch {
	case fe.body == oe.body || oSame:
		return fe, true, ""
	case fSame:
		return oe, true, ""
	}
	return fe, true, oe.body
}

// mergeOrder is file's keys, each key only other has placed after the file-only run that follows its shared anchor.
func mergeOrder(f, o mergeSide) []string {
	after := map[string][]string{} // shared key, "" for the start, to the other-only keys other has after it
	var anchors []string
	anchor := ""
	for _, k := range o.keys {
		if _, ok := f.ents[k]; ok {
			anchor = k
		} else if after[anchor] = append(after[anchor], k); len(after[anchor]) == 1 {
			anchors = append(anchors, anchor)
		}
	}
	var out []string
	flush := func(a string) { out = append(out, after[a]...); delete(after, a) }
	anchor = ""
	for _, k := range f.keys {
		if _, shared := o.ents[k]; shared {
			flush(anchor)
			anchor = k
		}
		out = append(out, k)
	}
	for _, a := range append([]string{anchor}, anchors...) { // the tail run, then any anchor file orders differently
		flush(a)
	}
	return out
}

// renderMerged writes the entries under pre's preamble, separated as file separates them and ending as file ends.
func renderMerged(pre Doc, ents []mergeEntry, f, o mergeSide) []byte {
	sep, end := 0, 1
	if pre.Grammar == GrammarDated {
		sep = 1
	}
	for _, s := range []mergeSide{o, f} { // file's habits win over other's
		if n := len(s.keys); n > 0 {
			end = s.ents[s.keys[n-1]].tail
			if n > 1 {
				sep = s.ents[s.keys[0]].tail
			}
		}
	}
	d := Doc{Name: pre.Name, Grammar: pre.Grammar, Front: pre.Front, Header: pre.Header, Hidden: pre.Hidden}
	for i, e := range ents {
		tail := e.tail
		if i == len(ents)-1 {
			tail = end
		} else if e.last {
			tail = sep
		}
		d.Entries = append(d.Entries, DocEntry{Lines: append(strings.Split(e.body, "\n"), make([]string, tail)...)})
	}
	return d.Render()
}
