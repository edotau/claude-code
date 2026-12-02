package paths

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"
)

// RacyWindow excludes recent modification or change times that may hide a same-tick rewrite.
const RacyWindow = 2 * time.Second

var stampNow = time.Now

// SetStampNowForTest replaces the stamp clock and returns its restore; callers must not run in parallel.
func SetStampNowForTest(now func() time.Time) func() {
	old := stampNow
	stampNow = now
	return func() { stampNow = old }
}

// stamp identifies a file by presence, modification time, size, inode and change time.
type stamp struct {
	present bool
	mtime   int64
	size    int64
	ino     uint64
	ctime   int64
}

// StampCache memoizes a file-derived value while its stamp holds; errors and racy reads are never kept.
type StampCache[T any] struct {
	mu       sync.Mutex
	m        map[string]stampEntry[T]
	inflight map[stampKey]*stampCall[T]

	stats *cacheStats
}

// NewStampCache returns a StampCache whose counts show in CacheStats under name.
func NewStampCache[T any](name string) *StampCache[T] {
	return &StampCache[T]{stats: registerStats(name)}
}

type stampEntry[T any] struct {
	stamp stamp
	val   T
}

type stampKey struct {
	path  string
	stamp stamp
}

type stampCall[T any] struct {
	done     chan struct{}
	val      T
	err      error
	panicked bool
}

// Get returns the value for path, calling load unless the file's stamp matches a settled earlier read.
func (c *StampCache[T]) Get(path string, load func() (T, error)) (T, error) {
	now := stampNow()
	st, statErr := statStamp(path)
	if statErr != nil {
		c.stats.miss()
		return load()
	}
	call, leader, hit, val := c.begin(path, st, settled(st, now))
	if hit {
		return val, nil
	}
	if !leader {
		<-call.done
		if !call.panicked && call.err == nil {
			c.stats.hit()
			return call.val, nil
		}
		c.stats.miss()
		if !call.panicked {
			return call.val, call.err
		}
		return load()
	}
	return c.runLoad(path, st, now, call, load)
}

func (c *StampCache[T]) begin(path string, st stamp, coalesce bool) (call *stampCall[T], leader, hit bool, val T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[path]; ok && e.stamp == st {
		c.stats.hit()
		return nil, false, true, e.val
	}
	key := stampKey{path, st}
	if coalesce {
		if existing, ok := c.inflight[key]; ok {
			return existing, false, false, val // the follower counts after the leader settles
		}
	}
	_, replaced := c.m[path]
	c.countMiss(replaced)
	if !coalesce {
		return nil, true, false, val
	}
	if c.inflight == nil {
		c.inflight = map[stampKey]*stampCall[T]{}
	}
	call = &stampCall[T]{done: make(chan struct{})}
	c.inflight[key] = call
	return call, true, false, val
}

func (c *StampCache[T]) runLoad(path string, st stamp, now time.Time, call *stampCall[T], load func() (T, error)) (T, error) {
	finished := false
	if call != nil {
		key := stampKey{path, st}
		defer func() {
			if !finished {
				call.panicked = true
			}
			c.mu.Lock()
			delete(c.inflight, key)
			c.mu.Unlock()
			close(call.done)
		}()
	}
	val, err := load()
	if call != nil {
		call.val, call.err, finished = val, err, true
	}
	if err != nil {
		return val, err
	}
	if after, afterErr := statStamp(path); afterErr == nil && st == after && settled(after, now) {
		c.mu.Lock()
		if c.m == nil {
			c.m = map[string]stampEntry[T]{}
		}
		c.m[path] = stampEntry[T]{stamp: st, val: val}
		c.mu.Unlock()
	}
	return val, nil
}

func (c *StampCache[T]) countMiss(replaced bool) {
	c.stats.miss()
	if replaced {
		c.stats.refresh()
	}
}

// statStamp reads path's stamp; a missing file is the absent stamp, any other stat error is returned.
func statStamp(path string) (stamp, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return stamp{}, nil
	}
	if err != nil {
		return stamp{}, err
	}
	ino, ctime := statIdentity(fi)
	return stamp{present: true, mtime: fi.ModTime().UnixNano(), size: fi.Size(), ino: ino, ctime: ctime}, nil
}

func settled(st stamp, now time.Time) bool {
	return !st.present || max(st.mtime, st.ctime) <= now.Add(-RacyWindow).UnixNano()
}
