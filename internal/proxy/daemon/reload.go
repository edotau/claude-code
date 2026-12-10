package daemon

import (
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/proxy/team"
)

const defaultReloadInterval = 5 * time.Second

// teamReloader hot-reloads proxy team rules when a watched config/vault file's mtime advances, throttled to avoid
// per-request stat syscalls and requiring no fsnotify dependency.
type teamReloader struct {
	watchPath string
	interval  time.Duration
	load      func() (*team.Teams, error)
	logf      func(string, ...any)

	nextCheck atomic.Int64 // unix nanos when the next mtime check is allowed
	mu        sync.RWMutex
	lastMod   int64
	failedMod int64 // suppresses repeated failing reloads for the same file mtime
	current   *team.Teams
}

func newTeamReloader(initial *team.Teams, watchPath string, interval time.Duration, load func() (*team.Teams, error), logf func(string, ...any)) *teamReloader {
	if interval <= 0 {
		interval = defaultReloadInterval
	}
	r := &teamReloader{watchPath: watchPath, interval: interval, load: load, logf: logf, current: initial}
	if info, err := os.Stat(watchPath); err == nil {
		r.lastMod = info.ModTime().UnixNano()
	}
	r.nextCheck.Store(time.Now().Add(interval).UnixNano())
	return r
}

func (r *teamReloader) Get() *team.Teams {
	if r == nil {
		return nil
	}
	now := time.Now().UnixNano()
	if r.load != nil && r.watchPath != "" && now >= r.nextCheck.Load() {
		r.maybeReload(now)
	}
	r.mu.RLock()
	cur := r.current
	r.mu.RUnlock()
	return cur
}

func (r *teamReloader) maybeReload(now int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now < r.nextCheck.Load() {
		return
	}
	r.nextCheck.Store(now + r.interval.Nanoseconds())
	info, err := os.Stat(r.watchPath)
	if err != nil {
		return
	}
	mod := info.ModTime().UnixNano()
	if mod == r.lastMod || mod == r.failedMod {
		return
	}
	next, err := r.load()
	if err != nil {
		r.failedMod = mod
		if r.logf != nil {
			r.logf("daemon: reload teams failed: %v", err)
		}
		return
	}
	r.failedMod = 0
	r.lastMod = mod
	r.current = next
}
