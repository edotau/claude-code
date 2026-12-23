package extract

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"go/build"
	"hash/crc32"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	memoFormat = "imports1"
	// memoRacy is how close to a scan's start a file time may be before an edit in the same tick could go unseen.
	memoRacy = 2 * time.Second
)

// ImportCache names the file holding per-file scan facts between processes; an empty Path disables it.
type ImportCache struct {
	Path    string
	Version string
}

type fileStamp struct{ size, mtime, ctime int64 }

type memoEntry struct {
	stamp   fileStamp
	payload string
}

// importMemo is read-only while files are scanned in parallel; save applies the changes afterwards.
type importMemo struct {
	path, header string
	racyFrom     int64
	entries      map[string]memoEntry
}

// loadMemo returns nil without a path; a missing, corrupt or outdated file gives an empty memo.
func loadMemo(cache ImportCache, module string) *importMemo {
	if cache.Path == "" {
		return nil
	}
	m := &importMemo{path: cache.Path, header: memoHeader(cache.Version, module),
		racyFrom: time.Now().Add(-memoRacy).UnixNano(), entries: map[string]memoEntry{}}
	data, err := os.ReadFile(cache.Path)
	if err != nil {
		return m
	}
	body, ok := bytes.CutPrefix(data, []byte(m.header))
	if ok && len(body) >= 4 && crc32.ChecksumIEEE(body[4:]) == binary.LittleEndian.Uint32(body) {
		m.decode(string(body[4:]))
	}
	return m
}

// memoHeader also stamps the executable, since a rebuilt binary may analyse unchanged files differently.
func memoHeader(version, module string) string {
	var binary fileStamp
	if exe, err := os.Executable(); err == nil {
		if info, err := os.Stat(exe); err == nil {
			binary = fileStamp{size: info.Size(), mtime: info.ModTime().UnixNano()}
		}
	}
	c := build.Default
	return fmt.Sprintf("%q\n", []any{memoFormat, version, runtime.Version(), module, c.GOOS, c.GOARCH,
		c.CgoEnabled, c.BuildTags, c.ToolTags, binary.size, binary.mtime})
}

func (m *importMemo) decode(body string) {
	w := &wire{in: body, decode: true}
	for len(w.in) > 0 && !w.bad {
		var key string
		var e memoEntry
		wireEntry(w, &key, &e)
		m.entries[key] = e
	}
	if w.bad {
		clear(m.entries)
	}
}

func wireEntry(w *wire, key *string, e *memoEntry) {
	wireString(w, key)
	wireInt(w, &e.stamp.size)
	wireInt(w, &e.stamp.mtime)
	wireInt(w, &e.stamp.ctime)
	wireString(w, &e.payload)
}

// memoKey separates entries by what was extracted; the NUL keeps the path recoverable.
func memoKey(rel string, opts ImportOptions) string {
	mode := byte('0')
	if !opts.SkipQuality {
		mode |= 1
	}
	if opts.NeedSymbols == nil || opts.NeedSymbols(path.Dir(rel)) {
		mode |= 2
	}
	return rel + "\x00" + string(mode)
}

// scan reuses the entry matching the file's stamp, else parses and returns the entry to keep.
func (m *importMemo) scan(ctx context.Context, root, rel, module string, opts ImportOptions) scannedFile {
	if m == nil || ctx.Err() != nil {
		facts, included, err := scanImportFile(root, rel, module, opts)
		return scannedFile{facts: facts, included: included, err: err}
	}
	key := memoKey(rel, opts)
	info, statErr := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	var stamp fileStamp
	if statErr == nil && info.Mode().IsRegular() {
		stamp = fileStamp{info.Size(), info.ModTime().UnixNano(), fsx.ChangeTime(info)}
	}
	if e, ok := m.entries[key]; ok && stamp.ctime != 0 && e.stamp == stamp {
		if facts, included, ok := decodeFacts(e.payload); ok {
			return scannedFile{facts: facts, included: included}
		}
	}
	facts, included, err := scanImportFile(root, rel, module, opts)
	result := scannedFile{facts: facts, included: included, err: err, key: key}
	if err == nil && stamp.ctime != 0 && stamp.mtime < m.racyFrom && stamp.ctime < m.racyFrom {
		result.entry = &memoEntry{stamp, encodeFacts(facts, included)}
	}
	return result
}

func encodeFacts(facts FileFacts, included bool) string {
	w := &wire{}
	w.bool(&included)
	if included {
		facts.Edges = slices.DeleteFunc(slices.Clone(facts.Edges), func(e graph.Edge) bool {
			return e.Kind != graph.EdgeImports
		})
		wireFacts(w, &facts)
	}
	return string(w.out)
}

func decodeFacts(payload string) (FileFacts, bool, bool) {
	w := &wire{in: payload, decode: true}
	var facts FileFacts
	var included bool
	w.bool(&included)
	if included {
		wireFacts(w, &facts)
	}
	return facts, included, !w.bad && w.in == ""
}

// save drops unlisted files and rewrites only on a change; a failed write leaves the next run to scan again.
func (m *importMemo) save(listed []string, scanned []scannedFile) {
	if m == nil {
		return
	}
	changed := false
	for _, f := range scanned {
		if f.entry != nil {
			m.entries[f.key], changed = *f.entry, true
		} else if _, ok := m.entries[f.key]; ok {
			delete(m.entries, f.key)
			changed = true
		}
	}
	for key := range m.entries {
		rel, _, _ := strings.Cut(key, "\x00")
		if _, ok := slices.BinarySearch(listed, rel); !ok {
			delete(m.entries, key)
			changed = true
		}
	}
	if changed {
		_ = fsx.WriteAtomicNoSync(m.path, m.encode(), 0o600)
	}
}

// encode sizes its buffer once, since the cache is several megabytes on a large checkout.
func (m *importMemo) encode() []byte {
	size := len(m.header) + 4
	for key, e := range m.entries {
		size += len(key) + len(e.payload) + 5*binary.MaxVarintLen64
	}
	w := &wire{out: append(make([]byte, 0, size), m.header...)}
	w.out = append(w.out, 0, 0, 0, 0)
	for key, e := range m.entries {
		wireEntry(w, &key, &e)
	}
	body := w.out[len(m.header):]
	binary.LittleEndian.PutUint32(body, crc32.ChecksumIEEE(body[4:]))
	return w.out
}
