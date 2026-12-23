// Package tree keeps dispatch inspection independent of the CLI and of process supervision.
package tree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

type Issue struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// Record.Dispatch is a read-only snapshot shared with the reader cache; nil preserves an unreadable entry.
type Record struct {
	info     os.FileInfo
	File     string              `json:"file"`
	Size     int64               `json:"size"`
	Modified time.Time           `json:"modified"`
	Dispatch *subagents.Dispatch `json:"dispatch,omitempty"`
	Error    string              `json:"error,omitempty"`
}

type ReadResult struct {
	Records []Record `json:"records"`
	Issues  []Issue  `json:"issues,omitempty"`
	Loaded  int      `json:"loaded"`
	Cached  int      `json:"cached"`
}

type Reader struct {
	dir     string
	mu      sync.Mutex
	cache   map[string]int
	ordered []Record
	scanned time.Time
	settled time.Time
}

// racyMargin widens git's racily-clean window so a coarse filesystem mtime cannot hide a rewrite in the same tick.
const racyMargin = 2 * time.Second

func NewReader(dir string) *Reader {
	return &Reader{dir: dir}
}

// Read shares a cached record only while identity, size and mtime agree and the mtime predates the last scan.
func (r *Reader) Read() ReadResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	start := time.Now()
	r.settled, r.scanned = r.scanned.Add(-racyMargin), start
	entries, err := r.recordNames()
	if err != nil {
		return ReadResult{Records: []Record{}, Issues: []Issue{{File: r.dir, Reason: err.Error()}}}
	}
	records := make([]Record, len(entries))
	cached := r.scanEntries(entries, records)
	if cached == len(records) && cached == len(r.ordered) && r.ordered != nil {
		return ReadResult{Records: slices.Clone(r.ordered), Cached: cached}
	}
	slices.SortFunc(records, compareRecords)
	r.ordered = records
	r.cache = make(map[string]int, len(records))
	for i := range records {
		r.cache[filepath.Base(records[i].File)] = i
	}
	return ReadResult{Records: slices.Clone(records), Cached: cached, Loaded: len(records) - cached}
}

// ReadIDs loads only the named records, so a lookup's cost does not grow with the dispatch history; it skips the cache.
func (r *Reader) ReadIDs(ids []string) ReadResult {
	out := ReadResult{Records: make([]Record, 0, len(ids))}
	for _, id := range ids {
		if id == "" || id != filepath.Base(id) {
			continue
		}
		if rec, ok := readNamed(filepath.Join(r.dir, id+".json")); ok {
			out.Records = append(out.Records, rec)
		}
	}
	out.Loaded = len(out.Records)
	return out
}

// changedReads is how often one record is read again when its writer replaces it mid-read.
const changedReads = 5

// readNamed rereads a record replaced mid-read, so a live dispatch never looks absent; ok is false without a file.
func readNamed(path string) (rec Record, ok bool) {
	for range changedReads {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return Record{}, false
		}
		if err != nil {
			return Record{File: path, Error: err.Error()}, true
		}
		if rec = loadRecord(path, info); rec.Error != errChanged.Error() {
			break
		}
	}
	return rec, true
}

// recordNames groups adjacent dispatches for decode locality on the first read.
func (r *Reader) recordNames() ([]string, error) {
	dir, err := os.Open(r.dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	names = slices.DeleteFunc(names, func(name string) bool {
		return !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".")
	})
	if r.ordered == nil {
		slices.Sort(names)
	}
	return names, err
}

const readWorkers = 8

// scanEntries batches metadata checks and decoding together, with one writer per result slot.
func (r *Reader) scanEntries(entries []string, records []Record) int {
	const batchSize = 32
	if len(entries) <= batchSize {
		return r.readBatch(entries, records)
	}
	starts := make([]int, (len(entries)+batchSize-1)/batchSize)
	for i := range starts {
		starts[i] = i * batchSize
	}
	hits, _ := parallel.Map(context.Background(), readWorkers, starts, func(_ context.Context, start int) (int, error) {
		end := min(start+batchSize, len(entries))
		return r.readBatch(entries[start:end], records[start:end]), nil
	})
	cached := 0
	for _, count := range hits {
		cached += count
	}
	return cached
}

func (r *Reader) readBatch(entries []string, records []Record) int {
	cached := 0
	for i, name := range entries {
		var path string
		idx, found := r.cache[name]
		if found {
			path = r.ordered[idx].File
		} else {
			path = filepath.Join(r.dir, name)
		}
		info, err := os.Lstat(path)
		if err != nil {
			records[i] = Record{File: path, Error: err.Error()}
			continue
		}
		if found {
			old := r.ordered[idx]
			if old.info != nil && os.SameFile(old.info, info) && old.Size == info.Size() &&
				old.Modified.Equal(info.ModTime()) && old.Modified.Before(r.settled) {
				records[i] = old
				cached++
				continue
			}
		}
		records[i] = loadRecord(path, info)
	}
	return cached
}

func loadRecord(path string, info os.FileInfo) Record {
	rec := Record{File: path, Size: info.Size(), Modified: info.ModTime()}
	if !info.Mode().IsRegular() {
		rec.Error = "not a regular dispatch record"
		return rec
	}
	dispatch, _, err := loadDispatch(path)
	if err != nil {
		rec.Error = err.Error()
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			rec.info = info
		}
		return rec
	}
	if err := unchanged(path, info); err != nil {
		rec.Error = err.Error()
		return rec
	}
	rec.Dispatch, rec.info = &dispatch, info
	return rec
}

func loadDispatch(path string) (subagents.Dispatch, []byte, error) {
	var dispatch subagents.Dispatch
	raw, err := os.ReadFile(path)
	if err != nil {
		return dispatch, nil, err
	}
	if err := json.Unmarshal(raw, &dispatch); err != nil {
		return dispatch, nil, fmt.Errorf("decode dispatch: %w", err)
	}
	if string(dispatch.ID)+".json" != filepath.Base(path) || dispatch.ID == "" {
		return dispatch, nil, errors.New("dispatch ID does not match record filename")
	}
	if !dispatch.Status.IsValid() {
		return dispatch, nil, errors.New("dispatch status is absent or unknown")
	}
	return dispatch, raw, nil
}

var errChanged = errors.New("dispatch changed during read; retry on next pass")

func unchanged(path string, before os.FileInfo) error {
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return errChanged
	}
	return nil
}

func compareRecords(a, b Record) int {
	at, bt := recordTime(a), recordTime(b)
	if n := bt.Compare(at); n != 0 {
		return n
	}
	return strings.Compare(a.File, b.File)
}

func recordTime(record Record) time.Time {
	if record.Dispatch != nil && !record.Dispatch.Time.IsZero() {
		return record.Dispatch.Time
	}
	return record.Modified
}
