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
	dir   string
	mu    sync.Mutex
	cache map[string]Record
}

func NewReader(dir string) *Reader {
	return &Reader{dir: dir, cache: make(map[string]Record)}
}

// Read retains failures as entries and reloads only when size or mtime changes; removed paths leave the cache.
func (r *Reader) Read() ReadResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := ReadResult{Records: []Record{}}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		result.Issues = append(result.Issues, Issue{File: r.dir, Reason: err.Error()})
		return result
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") && !strings.HasPrefix(entry.Name(), ".") {
			paths = append(paths, filepath.Join(r.dir, entry.Name()))
		}
	}
	// The cache is only read here. On 1,691 records 4 workers cut wall time to a third for 7% more CPU; more add CPU only.
	reads, _ := parallel.Map(context.Background(), readWorkers, paths, func(_ context.Context, path string) (entryRead, error) {
		record, cached := r.readEntry(path)
		return entryRead{record, cached}, nil
	})
	next := make(map[string]Record, len(reads))
	for _, read := range reads {
		result.Records = append(result.Records, read.record)
		if read.cached {
			result.Cached++
		} else {
			result.Loaded++
		}
		next[read.record.File] = read.record
	}
	r.cache = next
	slices.SortFunc(result.Records, compareRecords)
	return result
}

// readWorkers bounds the parallel record loads of one Read.
const readWorkers = 4

// entryRead is one record and whether it came from the cache.
type entryRead struct {
	record Record
	cached bool
}

func (r *Reader) readEntry(path string) (Record, bool) {
	record := Record{File: path}
	info, err := os.Lstat(path)
	if err != nil {
		record.Error = err.Error()
		return record, false
	}
	record.Size, record.Modified = info.Size(), info.ModTime()
	if !info.Mode().IsRegular() {
		record.Error = "not a regular dispatch record"
		return record, false
	}
	if old, ok := r.cache[path]; ok && old.Size == record.Size && old.Modified.Equal(record.Modified) {
		return old, true
	}
	dispatch, _, err := loadDispatch(path)
	if err == nil {
		err = unchanged(path, info)
	}
	if err != nil {
		record.Error = err.Error()
		return record, false
	}
	record.Dispatch = &dispatch
	return record, false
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

func unchanged(path string, before os.FileInfo) error {
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return errors.New("dispatch changed during read; retry on next pass")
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
