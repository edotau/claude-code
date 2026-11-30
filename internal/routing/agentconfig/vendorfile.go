// Agent-file versions, baselines and lost-line detection behind CommitFile, plus the per-file revert.
package agentconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// RenderOptions controls one generate pass.
type RenderOptions struct {
	Agents     []string  // agents to render; default DefaultAgents
	DryRun     bool      // print the rendered blocks; write nothing
	Check      bool      // report drift; never writes
	Home       string    // overrides os.UserHomeDir() for agent config paths (tests)
	Out        io.Writer // status lines; nil -> os.Stdout
	ForceHomes bool      // force agent-config renders even when CLAUDE_CONFIG_DIR is not the default ~/.claude
	// Confirm asks whether to overwrite path given its lost hand-edited lines; nil means write and warn.
	Confirm func(path string, lost []string) bool
	// staged is the write queue CommitFile appends to; Stage sets it, RenderPlan.Apply runs it.
	staged     *[]stagedWrite
	projection *projectedRulesWrite
}

// RenderPlan holds ordered agent writes after all selected renders have validated.
type RenderPlan struct {
	writes []stagedWrite
}

// stagedWrite is one queued write; path is the file Apply snapshots for rollback ("" for none).
type stagedWrite struct {
	path  string
	write func() error
	undo  func() error // optional: reverses write for state outside path (a vault baseline); nil for none
}

// Apply performs the staged writes in order; on the first error it restores every config file already written.
func (p *RenderPlan) Apply() error {
	var done []snapshot
	for _, w := range p.writes {
		snap, err := takeSnapshot(w.path)
		if err != nil {
			return errors.Join(err, restore(done))
		}
		if err := w.write(); err != nil {
			snap.wrote, snap.wroteAbsent = snap.data, snap.absent
			return errors.Join(err, restore(append(done, snap)))
		}
		snap.undo = w.undo
		if snap.path != "" {
			var rerr error
			if snap.wrote, snap.wroteAbsent, rerr = readWrote(snap.path); rerr != nil {
				return errors.Join(rerr, restore(append(done, snap)))
			}
		}
		done = append(done, snap)
	}
	return nil
}

// snapshot is a config file's bytes before a staged write; absent means it did not exist.
type snapshot struct {
	path   string
	data   []byte
	absent bool
	undo   func() error
	// wrote is what the file held right after this plan's write; restore touches the file only while it still does.
	wrote       []byte
	wroteAbsent bool
}

func readWrote(path string) (data []byte, absent bool, err error) {
	data, existed, err := ReadExisting(path)
	return data, !existed && err == nil, err
}

func takeSnapshot(path string) (snapshot, error) {
	if path == "" {
		return snapshot{}, nil
	}
	data, existed, err := ReadExisting(path)
	return snapshot{path: path, data: data, absent: !existed && err == nil}, err
}

// restore puts snapshots back newest first, so a failed multi-file render leaves no half-applied pair.
func restore(done []snapshot) error {
	var errs []error
	for _, s := range slices.Backward(done) {
		if s.undo != nil {
			errs = append(errs, s.undo())
		}
		if s.path != "" {
			errs = append(errs, paths.WithFileLock(s.path, func() error { return restoreFile(s) }))
		}
	}
	return errors.Join(errs...)
}

// restoreFile reverts s.path only while it still holds what this plan wrote; a later edit by another writer stays.
func restoreFile(s snapshot) error {
	cur, absent, err := readWrote(s.path)
	if err != nil {
		return err
	}
	if absent != s.wroteAbsent || !bytes.Equal(cur, s.wrote) {
		return fmt.Errorf("rollback left %s alone: it changed after this render wrote it", s.path)
	}
	if s.absent {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return paths.AtomicWrite(s.path, s.data, 0o600)
}

// queue appends w to the staged writes, or runs it at once when the options were not built with Stage.
func (o RenderOptions) queue(w stagedWrite) error {
	if o.staged == nil {
		return w.write()
	}
	*o.staged = append(*o.staged, w)
	return nil
}

// Stage returns o with CommitFile writes queued onto p instead of written.
func (o RenderOptions) Stage(p *RenderPlan) RenderOptions {
	o.staged = &p.writes
	return o
}

// CommitFile is the shared dry-run/check/write decision once a renderer has the next byte slice.
func CommitFile(path string, raw, next []byte, existed bool, o RenderOptions, out io.Writer, label string) (bool, error) {
	changed, done, err := previewOrCheck(path, raw, next, o, out, label, func(changed bool) error {
		return reportCheck(path, raw, next, changed, out, label)
	})
	switch {
	case done:
		return changed, err
	case !changed:
		return false, reportUnchanged(path, next, existed, o, out, label)
	}
	// The no-op write snapshots the default baseline file; a fileOps baseline (codex vault) is restored by its undo.
	pre := stagedWrite{path: baselinePath(label, path), write: func() error { return nil }}
	if ops := fileOps[label]; ops.LoadBaseline != nil {
		var prev []byte
		pre.write = func() (err error) { prev, err = ops.LoadBaseline(path); return err }
		pre.undo = func() error {
			if prev == nil { // no previous baseline to put back: the ops cannot delete one
				return nil
			}
			return ops.SaveBaseline(path, prev)
		}
	}
	if err := o.queue(pre); err != nil {
		return true, err
	}
	return true, o.queue(stagedWrite{path: path, write: func() error {
		return commitWrite(path, raw, next, existed, o, out, label)
	}, undo: o.projection.rollback})
}

// previewOrCheck is the dry-run/check half of every commit: done means the mode handled it, check runs for --check.
func previewOrCheck(path string, raw, next []byte, o RenderOptions, out io.Writer, label string, check func(changed bool) error) (changed, done bool, err error) {
	changed = !bytes.Equal(next, raw)
	switch {
	case o.DryRun:
		fmt.Fprintf(out, "--- %s (%s) ---\n%s\n", path, label, next)
		return changed, true, nil
	case o.Check:
		return changed, true, check(changed)
	}
	return changed, false, nil
}

// reportCheck prints --check drift and any hand-edited lines the render would lose.
func reportCheck(path string, raw, next []byte, changed bool, out io.Writer, label string) error {
	if changed {
		fmt.Fprintf(out, "%s: drift at %s\n", label, path)
	}
	lost, err := lostLinesFor(label, path, raw, next)
	if err != nil {
		return err
	}
	if len(lost) > 0 {
		fmt.Fprintf(out, "%s: %s has %d hand-edited line(s) not in this render:\n", label, path, len(lost))
		printLostLines(out, lost)
	}
	return nil
}

// reportUnchanged prints the "unchanged" line, first seeding or staging the baseline for an unchanged file.
func reportUnchanged(path string, next []byte, existed bool, o RenderOptions, out io.Writer, label string) error {
	if ops := fileOps[label]; ops.LoadBaseline != nil {
		base, err := ops.LoadBaseline(path)
		if err != nil {
			return err
		}
		if base == nil && existed {
			if err := o.queue(stagedWrite{write: func() error { return ops.SaveBaseline(path, next) }}); err != nil {
				return err
			}
		}
	} else if _, err := os.Stat(baselinePath(label, path)); os.IsNotExist(err) && existed {
		// Seed a missing baseline from an unchanged file, or later hand edits go undetected.
		if err := o.queue(stagedWrite{write: func() error { return seedBaseline(label, path, next, out) }}); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "%s: %s unchanged\n", label, path)
	return nil
}

// seedBaseline writes next as path's baseline under the lock unless a concurrent write created one; best-effort.
func seedBaseline(label, path string, next []byte, out io.Writer) error {
	err := paths.WithFileLock(baselinePath(label, path), func() error {
		if _, err := os.Stat(baselinePath(label, path)); !os.IsNotExist(err) {
			return nil
		}
		return writeBaseline(label, path, next)
	})
	if err != nil { // a lock or write failure must not fail Apply and roll back the config writes before it
		fmt.Fprintf(out, "%s: baseline: %v (next run can't detect hand edits)\n", label, err)
	}
	return nil
}

// commitWrite is every CommitFile staged write: lost-lines check, write, baseline refresh.
func commitWrite(path string, raw, next []byte, existed bool, o RenderOptions, out io.Writer, label string) error {
	lost, err := lostLinesFor(label, path, raw, next)
	if err != nil {
		return err
	}
	if len(lost) > 0 && !confirmLost(path, lost, o, out, label) {
		return nil
	}
	write := func() error {
		return paths.WithFileLock(baselinePath(label, path), func() error {
			return writeLocked(path, raw, next, existed, out, label)
		})
	}
	if o.projection != nil {
		return o.projection.commit(write)
	}
	return write()
}

// confirmLost reports lines the write would lose and returns false when the user kept their edits.
func confirmLost(path string, lost []string, o RenderOptions, out io.Writer, label string) bool {
	if o.Confirm == nil {
		fmt.Fprintf(out, "%s: overwrote %d hand-edited line(s) in %s; `claude-code configure revert` restores\n",
			label, len(lost), path)
		printLostLines(out, lost)
		return true
	}
	fmt.Fprintf(out, "%s: %s has %d hand-edited line(s) that would be lost:\n", label, path, len(lost))
	printLostLines(out, lost)
	if !o.Confirm(path, lost) {
		fmt.Fprintf(out, "%s: kept %s (your edits)\n", label, path)
		return false
	}
	return true
}

// writeLocked re-checks path is unchanged since read, writes it, and refreshes its baseline.
func writeLocked(path string, raw, next []byte, existed bool, out io.Writer, label string) error {
	if cur, err := os.ReadFile(path); (err == nil) != existed || (existed && !bytes.Equal(cur, raw)) {
		return fmt.Errorf("%s: %s changed since it was read; re-run", label, path)
	}
	write := backupAndWrite
	if ops := fileOps[label]; ops.Write != nil {
		write = ops.Write
	}
	if err := write(path, raw, next, existed); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if err := writeBaseline(label, path, next); err != nil {
		fmt.Fprintf(out, "%s: baseline: %v (next run can't detect hand edits)\n", label, err)
	}
	fmt.Fprintf(out, "%s: wrote %s\n", label, path)
	return nil
}

// CommitOverlayFile is CommitFile without the lost-lines check and baseline: an overlay is never hand-edited.
func CommitOverlayFile(path string, raw, next []byte, o RenderOptions, out io.Writer, label string) (bool, error) {
	changed, done, err := previewOrCheck(path, raw, next, o, out, label, func(changed bool) error {
		if changed {
			fmt.Fprintf(out, "%s: drift at %s\n", label, path)
		}
		return nil
	})
	switch {
	case done:
		return changed, err
	case !changed:
		fmt.Fprintf(out, "%s: %s unchanged\n", label, path)
		return false, nil
	}
	return true, o.queue(stagedWrite{path: path, write: func() error {
		if _, err := paths.WriteIfChanged(path, next, 0o600); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		fmt.Fprintf(out, "%s: wrote %s\n", label, path)
		return nil
	}})
}

var _ = schemas.Register(schemas.Format{
	Name: "vendor-baseline", Owner: "internal/routing/agentconfig", Kind: schemas.Derived,
	Glob:    func() string { return filepath.Join(paths.StateDir(), "vendor-baseline", "*") },
	Version: 1, Keep: "raw bytes last written to a vendor file; reseeded when missing",
})

// backupAndWrite mirrors oldRaw (if the file existed), keeps the newest 5 versions, then replaces path with newRaw.
func backupAndWrite(path string, oldRaw, newRaw []byte, existed bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if existed {
		if _, err := paths.Backup(path, oldRaw); err != nil {
			return err
		}
		pruneMirror(path)
	}
	return paths.AtomicWrite(path, newRaw, 0o600)
}

// mirrorsOf returns path's cache-mirrored backups, newest first (the timestamp format sorts lexically).
func mirrorsOf(path string) []string {
	sample := paths.BackupPath(path, time.Now())
	prefix := sample[:strings.LastIndex(sample, ".bak-")+len(".bak-")]
	dir := filepath.Dir(prefix)
	entries, _ := os.ReadDir(dir) // not Glob: [, * and ? in path are literal
	var matches []string
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name()); strings.HasPrefix(p, prefix) {
			matches = append(matches, p)
		}
	}
	slices.Sort(matches)
	slices.Reverse(matches)
	return matches
}

func pruneMirror(path string) {
	const keep = 5
	versions := mirrorsOf(path)
	for _, v := range versions[min(keep, len(versions)):] {
		_ = os.Remove(v) // best-effort prune; a leftover old version is harmless
	}
}

// baselinePath is where the bytes this tool last wrote to path are cached, keyed by label+path.
func baselinePath(label, path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(paths.StateDir(), "vendor-baseline", label+"-"+hex.EncodeToString(sum[:4]))
}

func writeBaseline(label, path string, next []byte) error {
	if ops := fileOps[label]; ops.SaveBaseline != nil {
		return ops.SaveBaseline(path, next)
	}
	return paths.AtomicWrite(baselinePath(label, path), next, 0o600)
}

// lostLinesFor reports on-disk lines in neither the saved baseline nor next: hand edits this write would erase.
func lostLinesFor(label, path string, theirs, next []byte) ([]string, error) {
	var base []byte
	var err error
	if ops := fileOps[label]; ops.LoadBaseline != nil {
		base, err = ops.LoadBaseline(path)
	} else {
		base, err = os.ReadFile(baselinePath(label, path))
	}
	if err != nil && !os.IsNotExist(err) { // both loaders return nil bytes with an error
		return nil, err
	}
	if base == nil {
		return nil, nil
	}
	return lostLines(theirs, base, next, strings.HasSuffix(path, ".json")), nil
}

// lostLines returns theirs-only lines (trimmed, de-duplicated; comma-insensitive for JSON) in neither base nor next.
func lostLines(theirs, base, next []byte, json bool) []string {
	in := func(b []byte) map[string]bool {
		m := map[string]bool{}
		for l := range strings.SplitSeq(string(b), "\n") {
			if l = strings.TrimRight(l, " \t\r"); json { // a JSON trailing comma moves when keys reorder: no hand edit
				l = strings.TrimSuffix(l, ",")
			}
			if l != "" {
				m[l] = true
			}
		}
		return m
	}
	baseSet, nextSet := in(base), in(next)
	var lost []string
	for l := range in(theirs) {
		if !baseSet[l] && !nextSet[l] {
			lost = append(lost, l)
		}
	}
	sort.Strings(lost) // deterministic order for output and tests
	return lost
}

// printLostLines indents each lost line for display under a warning/prompt header, credential shapes redacted.
func printLostLines(out io.Writer, lines []string) {
	for _, l := range lines {
		fmt.Fprintf(out, "    %s\n", textutil.RedactSecrets(l))
	}
}

// --- revert: step each agent file back to its newest backup version ---

// FileOps are a vendor file's deviations from CommitFile's default flow, registered per label from an init.
type FileOps struct {
	Write        func(path string, oldRaw, newRaw []byte, existed bool) error // default backupAndWrite
	LoadBaseline func(path string) ([]byte, error)                            // default: the cached bytes
	SaveBaseline func(path string, next []byte) error
	Revert       func(path string, dryRun bool, out io.Writer) error
}

var fileOps = map[string]FileOps{}

// RegisterFileOps sets label's FileOps; it runs from an init, never at call time, and panics on a half baseline.
func RegisterFileOps(label string, ops FileOps) {
	if (ops.LoadBaseline == nil) != (ops.SaveBaseline == nil) {
		panic("agentconfig: RegisterFileOps " + label + ": LoadBaseline and SaveBaseline go together")
	}
	fileOps[label] = ops
}

// LabelPath is one file this tool can write, named by its CommitFile label.
type LabelPath struct{ Label, Path string }

// HomeOr is home, else the user's home directory.
func HomeOr(home string) (string, error) {
	if home != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

// RevertOne restores path from its newest cache-mirrored backup and removes it so the next revert goes further back.
func RevertOne(label, path string, dryRun bool, out io.Writer) error {
	if ops := fileOps[label]; ops.Revert != nil {
		return ops.Revert(path, dryRun, out)
	}
	m := mirrorsOf(path)
	if len(m) == 0 {
		fmt.Fprintf(out, "%s: no backup to revert for %s\n", label, path)
		return nil
	}
	src := m[0]
	if dryRun {
		fmt.Fprintf(out, "%s: would restore %s from %s\n", label, path, src)
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if err := paths.AtomicWrite(path, data, 0o600); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	_ = os.Remove(src) // consumed: the next revert falls through to the next-newest version
	fmt.Fprintf(out, "%s: restored %s from %s\n", label, path, src)
	return nil
}

// ReadExisting reads path; a missing file is (nil, false, nil), any other read failure is an error.
func ReadExisting(path string) (raw []byte, existed bool, err error) {
	raw, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// CommitJSONObject lets mutate edit path's JSON object and commits it; an unreadable or non-object file is skipped.
func CommitJSONObject(path string, o RenderOptions, out io.Writer, label string, mutate func(obj map[string]any, existed bool) bool) (bool, error) {
	raw, existed, err := ReadExisting(path)
	if err != nil {
		fmt.Fprintf(out, "%s: skipped: cannot read %s: %v\n", label, path, err)
		return false, nil
	}
	obj := map[string]any{}
	before := []byte("{}") // a blank existing file is an empty object, as in DecodeRawObject
	if len(bytes.TrimSpace(raw)) > 0 {
		if obj, err = decodePlainObject(raw); err != nil {
			fmt.Fprintf(out, "%s: skipped: %s is not plain JSON: %v\n", label, path, err)
			return false, nil
		}
		if before, err = textutil.MarshalNoEscape(obj); err != nil {
			return false, fmt.Errorf("%s: %w", label, err)
		}
	}
	if !mutate(obj, existed) {
		return false, nil
	}
	next, err := renderObject(obj, before, raw, existed)
	if err != nil {
		return false, fmt.Errorf("%s: %w", label, err)
	}
	return CommitFile(path, raw, next, existed, o, out, label)
}

// renderObject is obj as indented JSON; raw itself when obj holds the same values as before (no rewrite).
func renderObject(obj map[string]any, before, raw []byte, existed bool) ([]byte, error) {
	body, err := textutil.MarshalIndentNoEscape(obj)
	if err != nil {
		return nil, err
	}
	// Same values as the file: its key order, spacing and \u003c escapes stay as the vendor wrote them.
	if after, err := textutil.MarshalNoEscape(obj); existed && err == nil && bytes.Equal(before, after) {
		return raw, nil
	}
	return append(body, '\n'), nil
}

// decodePlainObject decodes raw as one JSON object with numbers kept verbatim, so equality never loses float precision.
func decodePlainObject(raw []byte) (map[string]any, error) {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF { // More() is false for a stray } or ]
		return nil, errors.New("trailing data after the top-level value")
	}
	if obj == nil { // "null" decodes without error but leaves obj nil, not an empty object
		return nil, errors.New("not an object")
	}
	return obj, nil
}

// SameJSONObject reports whether a and b are JSON objects of equal value, whatever their spacing and key order.
func SameJSONObject(a, b []byte) bool {
	x, errA := decodePlainObject(a)
	y, errB := decodePlainObject(b)
	return errA == nil && errB == nil && reflect.DeepEqual(x, y)
}

// HooksFileBytes is raw when merged holds the same JSON object (respacing is no drift), else merged + newline.
func HooksFileBytes(raw, merged []byte) []byte {
	if SameJSONObject(raw, merged) {
		return raw
	}
	return append(merged, '\n')
}

// RenderHooksFile writes body to path, merged over whatever is already there.
func RenderHooksFile(path string, body []byte, merge func(existing, body []byte) ([]byte, error), o RenderOptions, out io.Writer, label string) (bool, error) {
	raw, existed, err := ReadExisting(path)
	if err != nil {
		return false, fmt.Errorf("%s: %w", label, err)
	}
	next, err := merge(raw, body)
	if err != nil {
		return false, fmt.Errorf("%s: %w", label, err)
	}
	return CommitFile(path, raw, HooksFileBytes(raw, next), existed, o, out, label)
}

// DecodeRawObject decodes raw as a JSON object of raw values; blank is empty, JSON null is refused.
func DecodeRawObject(raw []byte) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil { // json null unmarshals to a nil map: not an object, so refuse to overwrite it
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

// decodeRawEvents decodes a "hooks" field (event -> raw entries); an absent field is an empty map.
func decodeRawEvents(raw json.RawMessage) (map[string][]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string][]json.RawMessage{}, nil
	}
	var m map[string][]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string][]json.RawMessage{}
	}
	return m, nil
}

// mergeHookEvents splices rendered at each event's first harness-owned item (else first), idempotently; codex, copilot.
func mergeHookEvents[T any](existing, rendered map[string][]T, classify func(T) (*T, bool)) map[string][]T {
	merged := map[string][]T{}
	for event, items := range existing {
		merged[event] = spliceEvent(items, rendered[event], classify)
	}
	for event, items := range rendered {
		if _, ok := existing[event]; !ok {
			merged[event] = items
		}
	}
	for event, items := range merged {
		if len(items) == 0 {
			delete(merged, event)
		}
	}
	return merged
}

// spliceEvent drops each item's harness-owned part per classify and splices block in at the first owned position.
func spliceEvent[T any](items, block []T, classify func(T) (*T, bool)) []T {
	var out []T
	insertAt := -1
	for _, item := range items {
		remainder, harnessOwned := classify(item)
		if harnessOwned && insertAt == -1 {
			insertAt = len(out)
		}
		if remainder != nil {
			out = append(out, *remainder)
		}
	}
	if insertAt == -1 {
		insertAt = 0 // no harness-owned item in this event: prepend, as if nothing existed before
	}
	result := make([]T, 0, len(out)+len(block))
	result = append(result, out[:insertAt]...)
	result = append(result, block...)
	result = append(result, out[insertAt:]...)
	return result
}

// MergeHooksTop merges body's "hooks" over existingRaw's per classify; next is the existing top level, updated.
func MergeHooksTop(existingRaw, body []byte, classify func(json.RawMessage) (*json.RawMessage, bool)) (next, renderedTop map[string]json.RawMessage, err error) {
	existingTop, err := DecodeRawObject(existingRaw)
	if err != nil {
		return nil, nil, fmt.Errorf("existing file: %w", err)
	}
	renderedTop, err = DecodeRawObject(body)
	if err != nil {
		return nil, nil, err
	}
	existingHooks, err := decodeRawEvents(existingTop["hooks"])
	if err != nil {
		return nil, nil, fmt.Errorf("existing file: %w", err)
	}
	renderedHooks, err := decodeRawEvents(renderedTop["hooks"])
	if err != nil {
		return nil, nil, err
	}
	hooksRaw, err := textutil.MarshalNoEscape(mergeHookEvents(existingHooks, renderedHooks, classify))
	if err != nil {
		return nil, nil, err
	}
	next = maps.Clone(existingTop) // DecodeRawObject never returns a nil map
	next["hooks"] = hooksRaw
	return next, renderedTop, nil
}

type projectedRulesState struct {
	Schema int                                       `json:"schema"`
	Agents map[string]map[string]map[string][]string `json:"agents"`
}

var projectedRulesFormat = schemas.Register(schemas.Format{
	Name: "agent-permission-projections", Owner: "internal/routing/agentconfig", Kind: schemas.Record,
	Glob: projectedRulesPath, New: func() any { return &projectedRulesState{} }, Version: 1,
	Keep: "ownership markers for permission rules; removing loses retraction history",
})

func projectedRulesPath() string {
	return filepath.Join(paths.StateDir(), "agentconfig", "agent-permission-projections.json")
}

type projectedRulesWrite struct {
	statePath, agent, vendor string
	previous, next           map[string][]string
	saved                    *snapshot
}

func readProjectedRules(path string) (projectedRulesState, []byte, error) {
	raw, existed, err := ReadExisting(path)
	state := projectedRulesState{Schema: 1, Agents: map[string]map[string]map[string][]string{}}
	if err != nil || !existed {
		return state, raw, err
	}
	state = projectedRulesState{}
	if _, err = schemas.Decode(projectedRulesFormat, raw, &state); err != nil {
		return state, raw, fmt.Errorf("permission projection record %s: %w", path, err)
	}
	if state.Agents == nil {
		return state, raw, fmt.Errorf("permission projection record %s: missing agents object", path)
	}
	return state, raw, nil
}

// CommitProjectedJSONObject binds ownership to the vendor path so alternate homes cannot retract each other's rules.
func CommitProjectedJSONObject(path string, o RenderOptions, out io.Writer, agent string, lists map[string][]string,
	mutate func(map[string]any, bool, map[string][]string) bool) (bool, error) {
	statePath := projectedRulesPath()
	state, _, err := readProjectedRules(statePath)
	if err != nil {
		return false, err
	}
	vendor, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	p := &projectedRulesWrite{statePath: statePath, agent: agent, vendor: vendor, previous: state.Agents[agent][vendor]}
	o.projection = p
	changed, err := CommitJSONObject(path, o, out, agent+"-settings", func(obj map[string]any, existed bool) bool {
		if !mutate(obj, existed, p.previous) {
			return false
		}
		p.next = projectedRulesPresent(obj, lists)
		return true
	})
	if err != nil || changed || o.DryRun || o.Check || p.next == nil || reflect.DeepEqual(p.next, p.previous) {
		return changed, err
	}
	// An unchanged vendor file still owes its record, or rules already present could never be retracted later.
	return false, o.queue(stagedWrite{path: statePath, write: func() error {
		return p.commit(func() error { return nil })
	}, undo: p.rollback})
}

// Record only surviving rules because vendor migrations may retire a translated legacy grant in the same render.
func projectedRulesPresent(obj map[string]any, lists map[string][]string) map[string][]string {
	perms, _ := obj["permissions"].(map[string]any)
	next := make(map[string][]string, len(lists))
	for key, rules := range lists {
		next[key] = []string{}
		entries, _ := perms[key].([]any)
		for _, rule := range rules {
			if slices.ContainsFunc(entries, func(v any) bool { s, ok := v.(string); return ok && s == rule }) {
				next[key] = append(next[key], rule)
			}
		}
	}
	return next
}

// MergeProjectedRules retains foreign entries in place; only an exact, previously recorded string can be removed.
func MergeProjectedRules(existing []any, previous, current []string, out io.Writer, agent, key string) []any {
	merged := make([]any, 0, len(existing)+len(current))
	seen := map[string]bool{}
	for _, entry := range existing {
		rule, plain := entry.(string)
		if plain && slices.Contains(previous, rule) && !slices.Contains(current, rule) {
			fmt.Fprintf(out, "%s-settings: removed %s rule %q\n", agent, key, rule)
			continue
		}
		merged = append(merged, entry)
		if plain {
			seen[rule] = true
		}
	}
	for _, rule := range current {
		if !seen[rule] {
			merged = append(merged, rule)
			seen[rule] = true
		}
	}
	return merged
}

func (p *projectedRulesWrite) commit(write func() error) error {
	return paths.WithFileLock(p.statePath, func() error {
		state, raw, err := readProjectedRules(p.statePath)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(state.Agents[p.agent][p.vendor], p.previous) {
			return fmt.Errorf("%s-settings: permission projection record changed; re-run", p.agent)
		}
		state.Agents[p.agent] = maps.Clone(state.Agents[p.agent])
		if state.Agents[p.agent] == nil {
			state.Agents[p.agent] = map[string]map[string][]string{}
		}
		state.Agents[p.agent][p.vendor] = p.next
		next, err := textutil.MarshalIndentNoEscape(state)
		if err != nil {
			return err
		}
		if err := write(); err != nil {
			return err
		}
		if err := paths.AtomicWrite(p.statePath, next, 0o600); err != nil {
			return err
		}
		p.saved = &snapshot{path: p.statePath, data: raw, absent: raw == nil, wrote: next}
		return nil
	})
}

func (p *projectedRulesWrite) rollback() error {
	if p == nil || p.saved == nil {
		return nil
	}
	return restore([]snapshot{*p.saved})
}
